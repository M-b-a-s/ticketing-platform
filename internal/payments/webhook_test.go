package payments

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/M-b-a-s/ticketing-platform/internal/payments/paymentstest"
	"github.com/M-b-a-s/ticketing-platform/internal/platform/database/db"
	"github.com/M-b-a-s/ticketing-platform/internal/platform/middleware"
)

type fakeWebhookStore struct {
	inserted  []db.InsertWebhookEventParams
	err       error
	duplicate bool
}

func (s *fakeWebhookStore) InsertWebhookEvent(_ context.Context, arg db.InsertWebhookEventParams) (pgtype.UUID, error) {
	s.inserted = append(s.inserted, arg)
	switch {
	case s.err != nil:
		return pgtype.UUID{}, s.err
	case s.duplicate:
		return pgtype.UUID{}, pgx.ErrNoRows
	}
	return id(1), nil
}

func deliver(h http.Handler, payload []byte, headers map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/webhooks/paystack", bytes.NewReader(payload))
	req.RemoteAddr = "203.0.113.10:4444"
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func legacyFor(payload []byte) map[string]string {
	return map[string]string{"X-Paystack-Signature": paymentstest.Legacy(testKey, payload)}
}

func webhookHandler(store *fakeWebhookStore, v *Verifier) *WebhookHandler {
	return NewWebhookHandler(store, v, slog.New(slog.NewTextHandler(io.Discard, nil)))
}

func TestAGenuineEventIsStoredAndAcknowledged(t *testing.T) {
	store := &fakeWebhookStore{}

	rec := deliver(webhookHandler(store, verifierAt(signedAt, testKey)), body, legacyFor(body))

	if rec.Code != http.StatusOK || len(store.inserted) != 1 {
		t.Fatalf("want 200 and one stored event, got %d and %d", rec.Code, len(store.inserted))
	}
	got := store.inserted[0]
	if got.Provider != "paystack" || got.EventType != "charge.success" || got.DedupeKey != "charge.success:302961" ||
		got.Status != "received" || !bytes.Equal(got.Payload, body) {
		t.Fatalf("unexpected stored event: %+v", got)
	}
}

func TestTheSigningSecretSchemeWorksEndToEnd(t *testing.T) {
	store := &fakeWebhookStore{}
	h := webhookHandler(store, verifierAt(signedAt, testKey, secretA))
	header := paymentstest.Header(signedAt.Unix(), body, paymentstest.Signer{KeyID: "whk_1", Secret: secretA})

	if rec := deliver(h, body, map[string]string{"Paystack-Signature": header}); rec.Code != http.StatusOK || len(store.inserted) != 1 {
		t.Fatalf("got %d, stored %d", rec.Code, len(store.inserted))
	}
}

func TestForgeriesAreRejectedAndStoreNothing(t *testing.T) {
	cases := map[string]map[string]string{
		"no signature":     {},
		"the wrong key":    {"X-Paystack-Signature": paymentstest.Legacy("sk_test_other", body)},
		"a different body": {"X-Paystack-Signature": paymentstest.Legacy(testKey, []byte(`{"event":"charge.success","data":{"id":1}}`))},
		"garbage":          {"X-Paystack-Signature": "not-a-signature"},
	}
	for name, headers := range cases {
		t.Run(name, func(t *testing.T) {
			store := &fakeWebhookStore{}

			rec := deliver(webhookHandler(store, verifierAt(signedAt, testKey)), body, headers)

			if rec.Code != http.StatusUnauthorized || len(store.inserted) != 0 {
				t.Fatalf("want 401 and nothing stored, got %d and %d", rec.Code, len(store.inserted))
			}
			if !strings.Contains(rec.Body.String(), "invalid_signature") || strings.Contains(rec.Body.String(), "mismatch") {
				t.Fatalf("the caller must get a generic answer, got %s", rec.Body)
			}
		})
	}
}

func TestADuplicateIsAcknowledgedNotRejected(t *testing.T) {
	store := &fakeWebhookStore{duplicate: true}

	rec := deliver(webhookHandler(store, verifierAt(signedAt, testKey)), body, legacyFor(body))

	if rec.Code != http.StatusOK {
		t.Fatalf("a repeat must still get 200 so Paystack stops retrying, got %d", rec.Code)
	}
}

func TestEventsWeDoNotActOnAreStoredAsIgnored(t *testing.T) {
	payload := []byte(`{"event":"transfer.success","data":{"id":5}}`)
	store := &fakeWebhookStore{}

	rec := deliver(webhookHandler(store, verifierAt(signedAt, testKey)), payload, legacyFor(payload))

	if rec.Code != http.StatusOK || len(store.inserted) != 1 || store.inserted[0].Status != "ignored" {
		t.Fatalf("want 200 and an ignored event, got %d %+v", rec.Code, store.inserted)
	}
}

func TestAnEventThatCouldNotBeStoredIsNotAcknowledged(t *testing.T) {
	store := &fakeWebhookStore{err: errors.New("database is down")}

	rec := deliver(webhookHandler(store, verifierAt(signedAt, testKey)), body, legacyFor(body))

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("an unsaved event must fail so Paystack delivers it again, got %d", rec.Code)
	}
}

func TestOversizedBodiesAreRefusedBeforeAnyWork(t *testing.T) {
	store := &fakeWebhookStore{}
	huge := bytes.Repeat([]byte("a"), maxWebhookBody+1)

	rec := deliver(webhookHandler(store, verifierAt(signedAt, testKey)), huge, legacyFor(huge))

	if rec.Code != http.StatusRequestEntityTooLarge || len(store.inserted) != 0 {
		t.Fatalf("want 413 and nothing stored, got %d", rec.Code)
	}
}

func TestSignedButUnreadablePayloadsAreRejected(t *testing.T) {
	for name, payload := range map[string][]byte{
		"not JSON":       []byte(`{nope`),
		"no event name":  []byte(`{"data":{"id":1}}`),
		"an empty event": []byte(`{"event":"","data":{}}`),
	} {
		t.Run(name, func(t *testing.T) {
			store := &fakeWebhookStore{}

			rec := deliver(webhookHandler(store, verifierAt(signedAt, testKey)), payload, legacyFor(payload))

			if rec.Code != http.StatusBadRequest || len(store.inserted) != 0 {
				t.Fatalf("want 400 and nothing stored, got %d", rec.Code)
			}
		})
	}
}

func TestTheOptionalIPAllowlist(t *testing.T) {
	paystackIP := netip.MustParseAddr("52.31.139.75")
	build := func() (*WebhookHandler, *fakeWebhookStore) {
		store := &fakeWebhookStore{}
		return webhookHandler(store, verifierAt(signedAt, testKey)).
			WithAllowedIPs([]netip.Addr{paystackIP}, middleware.ClientIP(true)), store
	}
	withIP := func(ip string) map[string]string {
		h := legacyFor(body)
		h["X-Forwarded-For"] = ip // as Nginx would set it
		return h
	}

	t.Run("an allowed address gets through", func(t *testing.T) {
		h, store := build()
		if rec := deliver(h, body, withIP("52.31.139.75")); rec.Code != http.StatusOK || len(store.inserted) != 1 {
			t.Fatalf("got %d, stored %d", rec.Code, len(store.inserted))
		}
	})
	t.Run("any other address is refused, even with a perfect signature", func(t *testing.T) {
		h, store := build()
		if rec := deliver(h, body, withIP("198.51.100.7")); rec.Code != http.StatusForbidden || len(store.inserted) != 0 {
			t.Fatalf("got %d, stored %d", rec.Code, len(store.inserted))
		}
	})
}

func TestDedupeKeys(t *testing.T) {
	sum := sha256.Sum256(body)
	cases := []struct {
		name, event, data, want string
	}{
		{"a numeric id", "charge.success", `{"id":302961,"reference":"r"}`, "charge.success:302961"},
		{"a large numeric id stays exact", "charge.success", `{"id":1234567890123456}`, "charge.success:1234567890123456"},
		{"a string id", "charge.success", `{"id":"abc","reference":"r"}`, "charge.success:abc"},
		{"the reference as a fallback", "charge.success", `{"reference":"tkt-9"}`, "charge.success:ref:tkt-9"},
		{"a hash as a last resort", "charge.success", `{}`, "charge.success:sha256:" + hex.EncodeToString(sum[:])},
		{"the event name keeps its own namespace", "refund.processed", `{"id":302961}`, "refund.processed:302961"},
	}
	for _, c := range cases {
		if got := dedupeKey(c.event, json.RawMessage(c.data), body); got != c.want {
			t.Errorf("%s: want %q, got %q", c.name, c.want, got)
		}
	}
}
