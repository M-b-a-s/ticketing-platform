package payments

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/M-b-a-s/ticketing-platform/internal/platform/database/db"
)

var (
	ErrNotFound            = errors.New("payments: not found")
	ErrProviderUnavailable = errors.New("payments: the payment provider could not start the payment")
)

// ConflictError is a well-formed request that cannot be satisfied in the order's current state.
type ConflictError struct{ Code, Message string }

func (e *ConflictError) Error() string { return "payments: " + e.Code }

func conflict(code, message string) error { return &ConflictError{Code: code, Message: message} }

type Config struct {
	CallbackURL string // where Paystack sends the buyer's browser afterwards; optional
}

type Service struct {
	store    Store
	provider Provider
	cfg      Config
}

func NewService(store Store, provider Provider, cfg Config) *Service {
	return &Service{store: store, provider: provider, cfg: cfg}
}

type Result struct {
	Order   db.Order
	Payment *db.Payment // nil when no payment is needed (a free order)
	Resumed bool        // true when an earlier attempt's checkout link was returned
}

// Start begins paying for one of the caller's orders, or resumes the attempt in progress.
func (s *Service) Start(ctx context.Context, userID, orderID pgtype.UUID) (Result, error) {
	order, err := s.store.GetOrder(ctx, db.GetOrderParams{ID: orderID, UserID: userID})
	if errors.Is(err, pgx.ErrNoRows) {
		return Result{}, ErrNotFound // someone else's order does not exist
	}
	if err != nil {
		return Result{}, err
	}
	if err := payable(order.Status); err != nil {
		return Result{}, err
	}

	if order.TotalKobo == 0 {
		return s.payFree(ctx, order)
	}

	user, err := s.store.GetUserByID(ctx, userID)
	if err != nil {
		return Result{}, err
	}

	// Step 1, one short transaction, no network: extend the hold and claim the attempt.
	held, attempt, resumed, err := s.claimAttempt(ctx, order)
	if err != nil {
		return Result{}, err
	}
	if resumed {
		return Result{Order: held, Payment: &attempt, Resumed: true}, nil
	}

	// Step 2, no transaction open: ask the provider for a checkout link.
	res, err := s.provider.Initialize(ctx, InitializeRequest{
		Email:       user.Email,
		AmountKobo:  attempt.AmountKobo,
		Currency:    attempt.Currency,
		Reference:   attempt.Reference,
		CallbackURL: s.cfg.CallbackURL,
	})
	if err == nil && (res.AuthorizationURL == "" || res.Reference != attempt.Reference) {
		err = &ProviderError{Op: "initialize", Message: "the answer did not match the request"}
	}
	if err != nil {
		// Mark the attempt dead so the buyer can retry at once. A fresh context, because
		// the request may be what was cancelled; if this write fails too, the stale-attempt
		// cleanup in step 1 of the next call recovers.
		_ = s.store.FailPayment(context.WithoutCancel(ctx), db.FailPaymentParams{ID: attempt.ID, Reason: failureReason(err)})
		return Result{}, fmt.Errorf("%w: %v", ErrProviderUnavailable, err)
	}

	// Step 3: remember the link so the buyer can resume checkout.
	if err := s.store.SetPaymentAuthorization(ctx, db.SetPaymentAuthorizationParams{
		ID: attempt.ID, AuthorizationUrl: res.AuthorizationURL,
	}); err != nil {
		return Result{}, err
	}
	attempt.AuthorizationUrl = pgtype.Text{String: res.AuthorizationURL, Valid: true}
	return Result{Order: held, Payment: &attempt}, nil
}

func payable(status string) error {
	switch status {
	case orderPending:
		return nil
	case orderPaid, orderFulfilled:
		return conflict("order_already_paid", "this order has already been paid for")
	case orderExpired:
		return conflict("order_expired", "this order expired and its tickets were released")
	default: // cancelled, refunded
		return conflict("order_not_payable", "this order can no longer be paid")
	}
}

func (s *Service) claimAttempt(ctx context.Context, order db.Order) (db.Order, db.Payment, bool, error) {
	var (
		held    db.Order
		attempt db.Payment
		resumed bool
	)
	err := s.store.InTx(ctx, func(tx Tx) error {
		var err error
		held, err = tx.ExtendOrderHold(ctx, db.ExtendOrderHoldParams{
			ID: order.ID, UserID: order.UserID,
			MinSeconds: int32(MinHoldWhilePaying.Seconds()), MaxSeconds: int32(MaxHold.Seconds()),
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return conflict("order_not_payable", "this order is no longer waiting for payment, or its hold has run out")
		}
		if err != nil {
			return err
		}

		if err := tx.FailStalePayments(ctx, db.FailStalePaymentsParams{
			OrderID: order.ID, StaleSeconds: int32(StaleAttemptAfter.Seconds()),
		}); err != nil {
			return err
		}

		open, err := tx.GetOpenPayment(ctx, order.ID)
		switch {
		case err == nil && open.AuthorizationUrl.Valid:
			attempt, resumed = open, true // the buyer already has a checkout link: hand it back
			return nil
		case err == nil: // another request is setting an attempt up right now
			return conflict("payment_in_progress", "a payment for this order is being set up, retry in a moment")
		case !errors.Is(err, pgx.ErrNoRows):
			return err
		}

		attempt, err = tx.CreatePayment(ctx, db.CreatePaymentParams{
			OrderID: order.ID, Reference: NewReference(), AmountKobo: order.TotalKobo, Currency: order.Currency,
		})
		if isUnique(err, "payments_one_open_attempt_per_order") { // lost a race with a concurrent request
			return conflict("payment_in_progress", "a payment for this order is being set up, retry in a moment")
		}
		return err
	})
	return held, attempt, resumed, err
}

// payFree settles an order that costs nothing: there is nothing to charge, so the
// order is simply marked paid, atomically.
func (s *Service) payFree(ctx context.Context, order db.Order) (Result, error) {
	var paid db.Order
	err := s.store.InTx(ctx, func(tx Tx) error {
		var err error
		paid, err = tx.MarkFreeOrderPaid(ctx, db.MarkFreeOrderPaidParams{ID: order.ID, UserID: order.UserID})
		// Stage 6: write the order.paid outbox event here, in this same transaction.
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		if cur, rerr := s.store.GetOrder(ctx, db.GetOrderParams{ID: order.ID, UserID: order.UserID}); rerr == nil {
			if perr := payable(cur.Status); perr != nil {
				return Result{}, perr // paid by a concurrent request, or no longer payable
			}
		}
		return Result{}, conflict("order_not_payable", "this order is no longer waiting for payment, or its hold has run out")
	}
	if err != nil {
		return Result{}, err
	}
	return Result{Order: paid}, nil
}

func failureReason(err error) string {
	msg := "initialize failed: " + err.Error()
	if len(msg) > maxFailureReasonLen {
		msg = msg[:maxFailureReasonLen]
	}
	return msg
}

func isUnique(err error, constraint string) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505" && pgErr.ConstraintName == constraint
}
