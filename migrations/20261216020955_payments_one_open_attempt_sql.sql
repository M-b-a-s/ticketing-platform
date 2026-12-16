-- +goose Up
-- At most one open (pending) payment attempt per order. Together with
-- payments_one_success_per_order, the database enforces the payment lifecycle.
CREATE UNIQUE INDEX payments_one_open_attempt_per_order ON payments (order_id) WHERE status = 'pending';

-- +goose Down
DROP INDEX payments_one_open_attempt_per_order;