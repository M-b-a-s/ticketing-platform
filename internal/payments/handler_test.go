package payments

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/M-b-a-s/ticketing-platform/internal/auth"
	"github.com/M-b-a-s/ticketing-platform/internal/platform/database/db"
	"github.com/M-b-a-s/ticketing-platform/internal/platform/uuidx"
)

const callerID = "00000000-0000-0000-0000-000000000009"

func routerFor(t *testing.T, svc *Service) (http.Handler, *auth.TokenManager) {
	t.Helper()
	tm, err := auth.NewTokenManager("0123456789abcdef0123456789abcdef", 15*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	h := NewHandler(svc, slog.New(slog.NewTextHandler(io.Discard, nil)))
	r := chi.NewRouter()
	r.Route("/v1", func(r chi.Router) {
		r.Group(func(r chi.Router) {
			r.Use(auth.Authenticate(tm))
			h.Routes(r)
		})
	})
	return r, tm
}

func post(r http.Handler, tm *auth.TokenManager, signedIn bool, path string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, path, nil)
	if signedIn {
		tok, _, _ := tm.Issue(callerID, callerID, auth.RoleCustomer)
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	return rec
}

var payPath = "/v1/orders/" + uuidx.String(id(10)) + "/pay"

func TestPayNeedsALogin(t *testing.T) {
	svc, _, _, _ := newFixture(order(orderPending, 1000000))
	r, tm := routerFor(t, svc)

	if rec := post(r, tm, false, payPath); rec.Code != http.StatusUnauthorized {
		t.Fatalf("want 401, got %d", rec.Code)
	}
}

func TestPayResponses(t *testing.T) {
	t.Run("a new attempt is a 201 with the checkout link", func(t *testing.T) {
		svc, _, _, _ := newFixture(order(orderPending, 1000000))
		r, tm := routerFor(t, svc)

		rec := post(r, tm, true, payPath)

		body := rec.Body.String()
		if rec.Code != http.StatusCreated || !strings.Contains(body, `"payment_required":true`) ||
			!strings.Contains(body, `"amount_kobo":1000000`) || !strings.Contains(body, `"authorization_url":"https://checkout.example/tkt-`) {
			t.Fatalf("unexpected response: %d %s", rec.Code, body)
		}
		if rec.Header().Get("Cache-Control") != "no-store" {
			t.Fatal("a payment link must never be cached")
		}
	})

	t.Run("a resumed attempt is a 200", func(t *testing.T) {
		svc, _, tx, _ := newFixture(order(orderPending, 1000000))
		tx.open = &db.Payment{ID: id(31), Reference: "tkt-existing", AmountKobo: 1000000, Currency: "NGN",
			AuthorizationUrl: pgtype.Text{String: "https://checkout.example/tkt-existing", Valid: true}}
		r, tm := routerFor(t, svc)

		if rec := post(r, tm, true, payPath); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "tkt-existing") {
			t.Fatalf("got %d: %s", rec.Code, rec.Body)
		}
	})

	t.Run("a free order says no payment is needed", func(t *testing.T) {
		svc, _, _, _ := newFixture(order(orderPending, 0))
		r, tm := routerFor(t, svc)

		rec := post(r, tm, true, payPath)

		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"payment_required":false`) ||
			!strings.Contains(rec.Body.String(), `"order_status":"paid"`) || strings.Contains(rec.Body.String(), "authorization_url") {
			t.Fatalf("got %d: %s", rec.Code, rec.Body)
		}
	})

	t.Run("someone else's order is a 404", func(t *testing.T) {
		svc, store, _, _ := newFixture(order(orderPending, 1))
		store.orderErr = pgx.ErrNoRows
		r, tm := routerFor(t, svc)

		if rec := post(r, tm, true, payPath); rec.Code != http.StatusNotFound {
			t.Fatalf("got %d", rec.Code)
		}
	})

	t.Run("an order that cannot be paid is a 409 with a code", func(t *testing.T) {
		svc, _, _, _ := newFixture(order(orderPaid, 1000000))
		r, tm := routerFor(t, svc)

		rec := post(r, tm, true, payPath)

		if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "order_already_paid") {
			t.Fatalf("got %d: %s", rec.Code, rec.Body)
		}
	})

	t.Run("provider trouble is a 502 that says when to retry", func(t *testing.T) {
		svc, _, _, prov := newFixture(order(orderPending, 1000000))
		prov.err = &ProviderError{Op: "initialize", Status: 500, Message: "boom", Temporary: true}
		r, tm := routerFor(t, svc)

		rec := post(r, tm, true, payPath)

		if rec.Code != http.StatusBadGateway || rec.Header().Get("Retry-After") == "" ||
			!strings.Contains(rec.Body.String(), "payment_provider_unavailable") || strings.Contains(rec.Body.String(), "boom") {
			t.Fatalf("got %d %v %s (the provider's own message must not reach the buyer)", rec.Code, rec.Header(), rec.Body)
		}
	})

	t.Run("a malformed order id is a 404", func(t *testing.T) {
		svc, _, _, _ := newFixture(order(orderPending, 1))
		r, tm := routerFor(t, svc)

		if rec := post(r, tm, true, "/v1/orders/not-a-uuid/pay"); rec.Code != http.StatusNotFound {
			t.Fatalf("got %d", rec.Code)
		}
	})
}
