package payments

import (
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/M-b-a-s/ticketing-platform/internal/auth"
	"github.com/M-b-a-s/ticketing-platform/internal/platform/httpx"
	"github.com/M-b-a-s/ticketing-platform/internal/platform/middleware"
	"github.com/M-b-a-s/ticketing-platform/internal/platform/uuidx"
)

type Handler struct {
	svc      *Service
	log      *slog.Logger
	payLimit *middleware.Limiter
}

func NewHandler(svc *Service, log *slog.Logger) *Handler { return &Handler{svc: svc, log: log} }

// WithPayLimit adds a per-user rate limit: every call can cost a provider API call.
func (h *Handler) WithPayLimit(l *middleware.Limiter) *Handler {
	h.payLimit = l
	return h
}

func (h *Handler) perUser(l *middleware.Limiter) func(http.Handler) http.Handler {
	if l == nil {
		return func(next http.Handler) http.Handler { return next }
	}
	return middleware.RateLimit(l, func(r *http.Request) string {
		id, _ := auth.IdentityFrom(r.Context())
		return id.UserID
	})
}

// Routes must be mounted behind auth.Authenticate, directly under /v1.
func (h *Handler) Routes(r chi.Router) {
	r.With(h.perUser(h.payLimit)).Post("/orders/{orderID}/pay", h.pay)
}

type paymentResponse struct {
	ID               string `json:"id"`
	Reference        string `json:"reference"`
	AmountKobo       int64  `json:"amount_kobo"`
	Currency         string `json:"currency"`
	AuthorizationURL string `json:"authorization_url"`
}

type payResponse struct {
	OrderID         string           `json:"order_id"`
	OrderStatus     string           `json:"order_status"`
	OrderExpiresAt  time.Time        `json:"order_expires_at"`
	PaymentRequired bool             `json:"payment_required"`
	Payment         *paymentResponse `json:"payment,omitempty"`
}

func (h *Handler) pay(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")

	var user pgtype.UUID
	if id, ok := auth.IdentityFrom(r.Context()); ok {
		if u, err := id.UserUUID(); err == nil {
			user = u
		}
	}
	if !user.Valid {
		httpx.WriteError(w, http.StatusUnauthorized, "missing_token", "authentication required", nil)
		return
	}
	orderID, err := uuidx.Parse(chi.URLParam(r, "orderID"))
	if err != nil {
		httpx.WriteError(w, http.StatusNotFound, "not_found", "not found", nil)
		return
	}

	res, err := h.svc.Start(r.Context(), user, orderID)

	var ce *ConflictError
	switch {
	case errors.Is(err, ErrNotFound):
		httpx.WriteError(w, http.StatusNotFound, "not_found", "not found", nil)
	case errors.As(err, &ce):
		httpx.WriteError(w, http.StatusConflict, ce.Code, ce.Message, nil)
	case errors.Is(err, ErrProviderUnavailable):
		h.log.WarnContext(r.Context(), "could not start a payment", "error", err)
		w.Header().Set("Retry-After", "5")
		httpx.WriteError(w, http.StatusBadGateway, "payment_provider_unavailable",
			"we could not start the payment, please try again in a moment", nil)
	case err != nil:
		h.log.ErrorContext(r.Context(), "starting a payment failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "something went wrong", nil)
	default:
		out := payResponse{
			OrderID:        uuidx.String(res.Order.ID),
			OrderStatus:    res.Order.Status,
			OrderExpiresAt: res.Order.ExpiresAt.Time.UTC(),
		}
		status := http.StatusOK // a free order, or a resumed attempt
		if res.Payment != nil {
			out.PaymentRequired = true
			out.Payment = &paymentResponse{
				ID: uuidx.String(res.Payment.ID), Reference: res.Payment.Reference,
				AmountKobo: res.Payment.AmountKobo, Currency: res.Payment.Currency,
				AuthorizationURL: res.Payment.AuthorizationUrl.String,
			}
			if !res.Resumed {
				status = http.StatusCreated // a new attempt
			}
		}
		httpx.WriteJSON(w, status, out)
	}
}
