-- name: InsertWebhookEvent :one
-- Stores an event once. A repeat of an event already stored returns no row (and leaves
-- the stored one untouched), which the caller reads as "duplicate". Events we do not act
-- on are stored as 'ignored' and already marked processed.
INSERT INTO webhook_events (provider, event_type, dedupe_key, payload, status, processed_at)
VALUES (sqlc.arg(provider), sqlc.arg(event_type), sqlc.arg(dedupe_key), sqlc.arg(payload)::jsonb,
        sqlc.arg(status)::text,
        CASE WHEN sqlc.arg(status)::text = 'ignored' THEN now() END)
ON CONFLICT (provider, dedupe_key) DO NOTHING
RETURNING id;