package payments

import (
	"context"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/M-b-a-s/ticketing-platform/internal/platform/database/db"
)

// Tx is what the "claim an attempt" transaction needs. *db.Queries satisfies it when
// bound to a transaction.
type Tx interface {
	ExtendOrderHold(ctx context.Context, arg db.ExtendOrderHoldParams) (db.Order, error)
	MarkFreeOrderPaid(ctx context.Context, arg db.MarkFreeOrderPaidParams) (db.Order, error)
	FailStalePayments(ctx context.Context, arg db.FailStalePaymentsParams) error
	GetOpenPayment(ctx context.Context, orderID pgtype.UUID) (db.Payment, error)
	CreatePayment(ctx context.Context, arg db.CreatePaymentParams) (db.Payment, error)
}

type Store interface {
	InTx(ctx context.Context, fn func(Tx) error) error

	// plain statements, outside any transaction
	GetOrder(ctx context.Context, arg db.GetOrderParams) (db.Order, error)
	GetUserByID(ctx context.Context, id pgtype.UUID) (db.GetUserByIDRow, error)
	SetPaymentAuthorization(ctx context.Context, arg db.SetPaymentAuthorizationParams) error
	FailPayment(ctx context.Context, arg db.FailPaymentParams) error
}

type PgStore struct {
	*db.Queries
	pool *pgxpool.Pool
}

func NewPgStore(pool *pgxpool.Pool) *PgStore { return &PgStore{Queries: db.New(pool), pool: pool} }

func (s *PgStore) InTx(ctx context.Context, fn func(Tx) error) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		return fn(db.New(tx))
	})
}
