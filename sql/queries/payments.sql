-- name: ExtendOrderHold :one
-- Guarantees a buyer who starts paying at least min_seconds of hold, but never lets an
-- order be held longer than max_seconds after it was created, so calling /pay again and
-- again cannot hold stock forever. Fails (no row) if the order is no longer pending or
-- its hold has already run out, which is also how it loses a race with the sweeper.
UPDATE orders
SET expires_at = GREATEST(expires_at,
                          LEAST(now() + (sqlc.arg(min_seconds)::int * interval '1 second'),
                                created_at + (sqlc.arg(max_seconds)::int * interval '1 second'))),
    updated_at = now()
WHERE id = sqlc.arg(id)
  AND user_id = sqlc.arg(user_id)
  AND status = 'pending'
  AND expires_at > now()
RETURNING *;

-- name: MarkFreeOrderPaid :one
-- Atomic pending -> paid for a zero-total order. No row means it was not pending, not free, or expired.
UPDATE orders
SET status = 'paid', paid_at = now(), updated_at = now()
WHERE id = sqlc.arg(id) AND user_id = sqlc.arg(user_id)
  AND status = 'pending' AND total_kobo = 0 AND expires_at > now()
RETURNING *;

-- name: FailStalePayments :exec
-- An attempt that never reached the provider (a crash between our two steps) must not
-- block the buyer for ever.
UPDATE payments
SET status = 'failed', failure_reason = 'initialize_interrupted', updated_at = now()
WHERE order_id = sqlc.arg(order_id)
  AND status = 'pending'
  AND authorization_url IS NULL
  AND created_at < now() - (sqlc.arg(stale_seconds)::int * interval '1 second');

-- name: GetOpenPayment :one
SELECT * FROM payments WHERE order_id = $1 AND status = 'pending';

-- name: CreatePayment :one
INSERT INTO payments (order_id, reference, amount_kobo, currency)
VALUES (sqlc.arg(order_id), sqlc.arg(reference), sqlc.arg(amount_kobo), sqlc.arg(currency))
RETURNING *;

-- name: SetPaymentAuthorization :exec
UPDATE payments
SET authorization_url = sqlc.arg(authorization_url)::text, updated_at = now()
WHERE id = sqlc.arg(id) AND status = 'pending';

-- name: FailPayment :exec
UPDATE payments
SET status = 'failed', failure_reason = sqlc.arg(reason)::text, updated_at = now()
WHERE id = sqlc.arg(id) AND status = 'pending';