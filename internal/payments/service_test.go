package payments

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/M-b-a-s/ticketing-platform/internal/platform/database/db"
)

func id(b byte) pgtype.UUID { return pgtype.UUID{Bytes: [16]byte{b}, Valid: true} }

var buyer = id(1)

type fakeTx struct {
	extendArg  db.ExtendOrderHoldParams
	extendErr  error
	extended   db.Order
	staleCalls []db.FailStalePaymentsParams
	open       *db.Payment
	created    []db.CreatePaymentParams
	createErr  error
	freeCalls  int
	freeErr    error
	freePaid   db.Order
}

func (f *fakeTx) ExtendOrderHold(_ context.Context, arg db.ExtendOrderHoldParams) (db.Order, error) {
	f.extendArg = arg
	return f.extended, f.extendErr
}

func (f *fakeTx) MarkFreeOrderPaid(context.Context, db.MarkFreeOrderPaidParams) (db.Order, error) {
	f.freeCalls++
	return f.freePaid, f.freeErr
}

func (f *fakeTx) FailStalePayments(_ context.Context, arg db.FailStalePaymentsParams) error {
	f.staleCalls = append(f.staleCalls, arg)
	return nil
}

func (f *fakeTx) GetOpenPayment(context.Context, pgtype.UUID) (db.Payment, error) {
	if f.open != nil {
		return *f.open, nil
	}
	return db.Payment{}, pgx.ErrNoRows
}

func (f *fakeTx) CreatePayment(_ context.Context, arg db.CreatePaymentParams) (db.Payment, error) {
	f.created = append(f.created, arg)
	if f.createErr != nil {
		return db.Payment{}, f.createErr
	}
	return db.Payment{ID: id(30), OrderID: arg.OrderID, Reference: arg.Reference,
		AmountKobo: arg.AmountKobo, Currency: arg.Currency, Status: "pending"}, nil
}

type fakeStore struct {
	tx       *fakeTx
	orders   []db.Order // successive GetOrder results; the last one repeats
	orderErr error
	user     db.GetUserByIDRow
	authSet  []db.SetPaymentAuthorizationParams
	failed   []db.FailPaymentParams
}

func (s *fakeStore) InTx(_ context.Context, fn func(Tx) error) error { return fn(s.tx) }

func (s *fakeStore) GetOrder(context.Context, db.GetOrderParams) (db.Order, error) {
	if s.orderErr != nil {
		return db.Order{}, s.orderErr
	}
	o := s.orders[0]
	if len(s.orders) > 1 {
		s.orders = s.orders[1:]
	}
	return o, nil
}

func (s *fakeStore) GetUserByID(context.Context, pgtype.UUID) (db.GetUserByIDRow, error) {
	return s.user, nil
}

func (s *fakeStore) SetPaymentAuthorization(_ context.Context, arg db.SetPaymentAuthorizationParams) error {
	s.authSet = append(s.authSet, arg)
	return nil
}

func (s *fakeStore) FailPayment(_ context.Context, arg db.FailPaymentParams) error {
	s.failed = append(s.failed, arg)
	return nil
}

type fakeProvider struct {
	calls  []InitializeRequest
	result InitializeResult
	err    error
}

func (p *fakeProvider) Initialize(_ context.Context, req InitializeRequest) (InitializeResult, error) {
	p.calls = append(p.calls, req)
	if p.err != nil {
		return InitializeResult{}, p.err
	}
	if p.result != (InitializeResult{}) {
		return p.result, nil
	}
	return InitializeResult{AuthorizationURL: "https://checkout.example/" + req.Reference, AccessCode: "ac_1", Reference: req.Reference}, nil
}

func order(status string, total int64) db.Order {
	return db.Order{ID: id(10), UserID: buyer, EventID: id(20), Status: status, TotalKobo: total, Currency: "NGN"}
}

func newFixture(o db.Order) (*Service, *fakeStore, *fakeTx, *fakeProvider) {
	tx := &fakeTx{extended: o, freePaid: db.Order{ID: o.ID, Status: orderPaid}}
	store := &fakeStore{tx: tx, orders: []db.Order{o}, user: db.GetUserByIDRow{Email: "payer@example.com"}}
	prov := &fakeProvider{}
	return NewService(store, prov, Config{CallbackURL: "https://shop.example/return"}), store, tx, prov
}

func asConflict(t *testing.T, err error, code string) {
	t.Helper()
	var ce *ConflictError
	if !errors.As(err, &ce) || ce.Code != code {
		t.Fatalf("want conflict %q, got %v", code, err)
	}
}

func TestStartingAPayment(t *testing.T) {
	svc, store, tx, prov := newFixture(order(orderPending, 1000000))

	res, err := svc.Start(context.Background(), buyer, id(10))
	if err != nil {
		t.Fatal(err)
	}

	if res.Resumed || res.Payment == nil || !strings.HasPrefix(res.Payment.AuthorizationUrl.String, "https://checkout.example/tkt-") {
		t.Fatalf("want a new attempt with a checkout link, got %+v", res)
	}
	if len(tx.created) != 1 || tx.created[0].AmountKobo != 1000000 || tx.created[0].Currency != "NGN" ||
		tx.created[0].OrderID != id(10) || !strings.HasPrefix(tx.created[0].Reference, "tkt-") {
		t.Fatalf("the attempt must record the order's own total: %+v", tx.created)
	}
	if tx.extendArg.MinSeconds != 600 || tx.extendArg.MaxSeconds != 1200 {
		t.Fatalf("the hold must be extended within its limits: %+v", tx.extendArg)
	}
	if len(tx.staleCalls) != 1 || tx.staleCalls[0].StaleSeconds != 60 {
		t.Fatalf("dead attempts must be cleaned up first: %+v", tx.staleCalls)
	}
	call := prov.calls[0]
	if len(prov.calls) != 1 || call.Email != "payer@example.com" || call.AmountKobo != 1000000 ||
		call.Currency != "NGN" || call.Reference != tx.created[0].Reference || call.CallbackURL != "https://shop.example/return" {
		t.Fatalf("the provider must be asked for exactly the order's amount: %+v", prov.calls)
	}
	if len(store.authSet) != 1 || store.authSet[0].AuthorizationUrl != res.Payment.AuthorizationUrl.String {
		t.Fatalf("the checkout link must be stored for resuming: %+v", store.authSet)
	}
}

func TestAnOpenAttemptIsResumedNotRepeated(t *testing.T) {
	svc, _, tx, prov := newFixture(order(orderPending, 1000000))
	tx.open = &db.Payment{ID: id(31), Reference: "tkt-existing", Status: "pending",
		AuthorizationUrl: pgtype.Text{String: "https://checkout.example/tkt-existing", Valid: true}}

	res, err := svc.Start(context.Background(), buyer, id(10))

	if err != nil || !res.Resumed || res.Payment.Reference != "tkt-existing" {
		t.Fatalf("want the existing attempt, got %+v %v", res, err)
	}
	if len(prov.calls) != 0 || len(tx.created) != 0 {
		t.Fatal("resuming must not call the provider or create another attempt")
	}
}

func TestAnAttemptStillBeingSetUpIsReportedAsInProgress(t *testing.T) {
	svc, _, tx, prov := newFixture(order(orderPending, 1000000))
	tx.open = &db.Payment{ID: id(31), Status: "pending"} // no checkout link yet

	_, err := svc.Start(context.Background(), buyer, id(10))

	asConflict(t, err, "payment_in_progress")
	if len(prov.calls) != 0 {
		t.Fatal("the provider must not be called twice for one attempt")
	}
}

func TestLosingTheRaceForTheOpenAttemptSlot(t *testing.T) {
	svc, _, tx, prov := newFixture(order(orderPending, 1000000))
	tx.createErr = &pgconn.PgError{Code: "23505", ConstraintName: "payments_one_open_attempt_per_order"}

	_, err := svc.Start(context.Background(), buyer, id(10))

	asConflict(t, err, "payment_in_progress")
	if len(prov.calls) != 0 {
		t.Fatal("the loser must not call the provider")
	}
}

func TestProviderFailureKillsTheAttemptAndAllowsARetry(t *testing.T) {
	svc, store, _, prov := newFixture(order(orderPending, 1000000))
	prov.err = &ProviderError{Op: "initialize", Status: 503, Message: "unavailable", Temporary: true}

	_, err := svc.Start(context.Background(), buyer, id(10))

	if !errors.Is(err, ErrProviderUnavailable) {
		t.Fatalf("want ErrProviderUnavailable, got %v", err)
	}
	if len(store.failed) != 1 || !strings.Contains(store.failed[0].Reason, "unavailable") || len(store.authSet) != 0 {
		t.Fatalf("the attempt must be marked failed and no link stored: failed=%+v set=%+v", store.failed, store.authSet)
	}
}

func TestAnAnswerThatDoesNotMatchTheRequestIsRefused(t *testing.T) {
	cases := map[string]InitializeResult{
		"no link":           {AuthorizationURL: "", Reference: "x"},
		"another reference": {AuthorizationURL: "https://checkout.example/x", Reference: "someone-elses"},
	}
	for name, result := range cases {
		t.Run(name, func(t *testing.T) {
			svc, store, _, prov := newFixture(order(orderPending, 1000000))
			prov.result = result

			_, err := svc.Start(context.Background(), buyer, id(10))

			if !errors.Is(err, ErrProviderUnavailable) || len(store.failed) != 1 || len(store.authSet) != 0 {
				t.Fatalf("want a failed attempt, got %v failed=%d set=%d", err, len(store.failed), len(store.authSet))
			}
		})
	}
}

func TestOnlyPayableOrdersCanStartAPayment(t *testing.T) {
	cases := map[string]string{
		orderPaid:      "order_already_paid",
		orderFulfilled: "order_already_paid",
		orderExpired:   "order_expired",
		"cancelled":    "order_not_payable",
		"refunded":     "order_not_payable",
	}
	for status, code := range cases {
		t.Run(status, func(t *testing.T) {
			svc, _, tx, prov := newFixture(order(status, 1000000))

			_, err := svc.Start(context.Background(), buyer, id(10))

			asConflict(t, err, code)
			if len(prov.calls) != 0 || len(tx.created) != 0 {
				t.Fatal("nothing may be started for an order in this state")
			}
		})
	}

	t.Run("someone else's order does not exist", func(t *testing.T) {
		svc, store, _, _ := newFixture(order(orderPending, 1))
		store.orderErr = pgx.ErrNoRows

		if _, err := svc.Start(context.Background(), buyer, id(10)); !errors.Is(err, ErrNotFound) {
			t.Fatalf("want ErrNotFound, got %v", err)
		}
	})

	t.Run("a hold that ran out meanwhile", func(t *testing.T) {
		svc, _, tx, prov := newFixture(order(orderPending, 1000000))
		tx.extendErr = pgx.ErrNoRows

		_, err := svc.Start(context.Background(), buyer, id(10))

		asConflict(t, err, "order_not_payable")
		if len(prov.calls) != 0 {
			t.Fatal("no payment may start after the hold ran out")
		}
	})
}

func TestAFreeOrderNeedsNoPayment(t *testing.T) {
	svc, _, tx, prov := newFixture(order(orderPending, 0))

	res, err := svc.Start(context.Background(), buyer, id(10))

	if err != nil || res.Payment != nil || res.Order.Status != orderPaid || tx.freeCalls != 1 {
		t.Fatalf("want a paid order and no payment, got %+v %v", res, err)
	}
	if len(prov.calls) != 0 || len(tx.created) != 0 {
		t.Fatal("a free order must never reach the provider")
	}
}

func TestAFreeOrderPaidByAConcurrentRequestIsReportedAsPaid(t *testing.T) {
	svc, store, tx, _ := newFixture(order(orderPending, 0))
	store.orders = []db.Order{order(orderPending, 0), order(orderPaid, 0)} // the re-read sees it paid
	tx.freeErr = pgx.ErrNoRows

	_, err := svc.Start(context.Background(), buyer, id(10))

	asConflict(t, err, "order_already_paid")
}
