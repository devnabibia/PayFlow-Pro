-- Merchant-facing in-app notifications. Dedupe keys make worker retries safe.
CREATE TABLE merchant_notifications (
    id          bigserial PRIMARY KEY,
    merchant_id text NOT NULL REFERENCES merchants(id) ON DELETE CASCADE,
    type        text NOT NULL CHECK (type IN ('billing','payment','security','system')),
    title       text NOT NULL,
    body        text NOT NULL,
    dedupe_key  text NOT NULL,
    created_at  timestamptz NOT NULL DEFAULT now(),
    read_at     timestamptz,
    UNIQUE (merchant_id, dedupe_key)
);
CREATE INDEX merchant_notifications_unread_idx
    ON merchant_notifications (merchant_id, created_at DESC)
    WHERE read_at IS NULL;
