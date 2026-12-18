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
	"net/netip"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/M-b-a-s/ticketing-platform/internal/platform/database/db"
	"github.com/M-b-a-s/ticketing-platform/internal/platform/httpx"
)

const (
	providerPaystack = "paystack"
	maxWebhookBody   = 1 << 20
	webhookReceived  = "received"
	webhookIgnored   = "ignored"
)

// supportedEvents are the Paystack events this system acts on. Everything else is
// acknowledged and stored as 'ignored', so Paystack stops retrying it.
var supportedEvents = map[string]bool{
	"charge.success":    true,
	"refund.pending":    true,
	"refund.processing": true,
	"refund.processed":  true,
	"refund.failed":     true,
}

type WebhookStore interface {
	InsertWebhookEvent(ctx context.Context, arg db.InsertWebhookEventParams) (pgtype.UUID, error)
}

func NewPgWebhookStore(pool *pgxpool.Pool) WebhookStore { return db.New(pool) }

type WebhookHandler struct {
	store    WebhookStore
	verifier *Verifier
	log      *slog.Logger
	allowed  map[netip.Addr]bool
	clientIP func(*http.Request) netip.Addr
}

func NewWebhookHandler(store WebhookStore, v *Verifier, log *slog.Logger) *WebhookHandler {
	return &WebhookHandler{store: store, verifier: v, log: log}
}

// WithAllowedIPs restricts the endpoint to the given source addresses (Paystack publishes
// three). Only enable it when clientIP reports the real caller; behind Nginx that needs
// TRUST_PROXY=true, otherwise every webhook looks like it comes from the proxy and is refused.
func (h *WebhookHandler) WithAllowedIPs(ips []netip.Addr, clientIP func(*http.Request) netip.Addr) *WebhookHandler {
	h.allowed = make(map[netip.Addr]bool, len(ips))
	for _, ip := range ips {
		h.allowed[ip] = true
	}
	h.clientIP = clientIP
	return h
}

type webhookEnvelope struct {
	Event string          `json:"event"`
	Data  json.RawMessage `json:"data"`
}

func (h *WebhookHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if len(h.allowed) > 0 && !h.allowed[h.clientIP(r)] {
		httpx.WriteError(w, http.StatusForbidden, "ip_not_allowed", "this address may not call this endpoint", nil)
		return
	}

	// The RAW bytes: the signature covers exactly what was sent, never a re-encoded copy.
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxWebhookBody))
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			httpx.WriteError(w, http.StatusRequestEntityTooLarge, "payload_too_large", "the request body is too large", nil)
			return
		}
		httpx.WriteError(w, http.StatusBadRequest, "unreadable_body", "the request body could not be read", nil)
		return
	}

	if _, err := h.verifier.Verify(body, r.Header); err != nil {
		h.log.WarnContext(r.Context(), "webhook rejected", "reason", err.Error()) // the reason is for us, never for the caller
		httpx.WriteError(w, http.StatusUnauthorized, "invalid_signature", "signature verification failed", nil)
		return
	}

	var ev webhookEnvelope
	if err := json.Unmarshal(body, &ev); err != nil || ev.Event == "" {
		h.log.ErrorContext(r.Context(), "a correctly signed webhook was not a valid event")
		httpx.WriteError(w, http.StatusBadRequest, "invalid_payload", "the payload is not a valid event", nil)
		return
	}

	status := webhookReceived
	if !supportedEvents[ev.Event] {
		status = webhookIgnored
	}
	_, err = h.store.InsertWebhookEvent(r.Context(), db.InsertWebhookEventParams{
		Provider:  providerPaystack,
		EventType: ev.Event,
		DedupeKey: dedupeKey(ev.Event, ev.Data, body),
		Payload:   body,
		Status:    status,
	})
	switch {
	case err == nil:
		h.log.InfoContext(r.Context(), "webhook stored", "event", ev.Event, "status", status)
	case errors.Is(err, pgx.ErrNoRows):
		h.log.InfoContext(r.Context(), "duplicate webhook acknowledged", "event", ev.Event)
	default:
		// Not stored, so NOT acknowledged: Paystack will deliver it again.
		h.log.ErrorContext(r.Context(), "could not store a webhook", "event", ev.Event, "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "something went wrong", nil)
		return
	}

	httpx.WriteJSON(w, http.StatusOK, map[string]bool{"received": true})
}

// dedupeKey identifies an event across retries and resends. Paystack gives no event id,
// so we use the event name plus the resource's own id (a transaction or refund id), then
// its reference, and only as a last resort a hash of the whole body. The event name stays
// in the key, so charge.success and refund.processed for the same id remain distinct.
func dedupeKey(event string, data json.RawMessage, body []byte) string {
	var d struct {
		ID        any    `json:"id"`
		Reference string `json:"reference"`
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber() // keep large ids exact, never as 1.23e+12
	_ = dec.Decode(&d)

	id := ""
	switch v := d.ID.(type) {
	case json.Number:
		id = v.String()
	case string:
		id = v
	}

	switch {
	case id != "":
		return event + ":" + id
	case d.Reference != "":
		return event + ":ref:" + d.Reference
	default:
		sum := sha256.Sum256(body)
		return event + ":sha256:" + hex.EncodeToString(sum[:])
	}
}
