-- Platform layer: multi-merchant accounts, API keys, pricing plans, refunds,
-- settlements, subscription invoices, transaction monitoring and an audit log.
-- Written to upgrade an existing 001 database in place.

-- ------------------------------------------------------- pricing plans ----
-- rules is a JSON array of {provider, kind, fixed, bps, min, max}; provider "*" matches any.
-- Amounts are minor units. Fee = fixed + bps/10000 * amount, clamped to [min, max] (max 0 = no cap).
CREATE TABLE fee_plans (
    id          text PRIMARY KEY,
    name        text NOT NULL,
    description text NOT NULL DEFAULT '',
    currency    char(3) NOT NULL DEFAULT 'KES',
    monthly_fee bigint NOT NULL DEFAULT 0 CHECK (monthly_fee >= 0),
    rules       jsonb  NOT NULL,
    active      boolean NOT NULL DEFAULT true,
    created_at  timestamptz NOT NULL DEFAULT now(),
    updated_at  timestamptz NOT NULL DEFAULT now()
);

INSERT INTO fee_plans (id, name, description, rules) VALUES
 ('standard', 'Standard', 'Pay as you go: 1.5% per collection, no subscription.',
  '[{"provider":"*","kind":"collection","fixed":0,"bps":150,"min":0,"max":0},
    {"provider":"*","kind":"payout","fixed":0,"bps":0,"min":0,"max":0},
    {"provider":"*","kind":"refund","fixed":0,"bps":0,"min":0,"max":0}]');

-- ------------------------------------------------------------ merchants ---
ALTER TABLE merchants
    ADD COLUMN status                 text NOT NULL DEFAULT 'active'
        CHECK (status IN ('pending_kyc','active','suspended','closed')),
    ADD COLUMN kyc_note               text NOT NULL DEFAULT '',
    ADD COLUMN contact_email          text NOT NULL DEFAULT '',
    ADD COLUMN plan_id                text NOT NULL DEFAULT 'standard' REFERENCES fee_plans(id),
    ADD COLUMN auto_refund_duplicates boolean NOT NULL DEFAULT false,
    -- Where settlements are paid. Admin-only to change (a changed destination is a fraud vector).
    ADD COLUMN settlement_provider    text,
    ADD COLUMN settlement_destination text,
    ADD COLUMN settlement_schedule    text NOT NULL DEFAULT 'manual' CHECK (settlement_schedule IN ('manual','daily')),
    ADD COLUMN settlement_min_amount  bigint NOT NULL DEFAULT 0 CHECK (settlement_min_amount >= 0),
    ADD COLUMN monitoring_config      jsonb NOT NULL DEFAULT '{}',
    ADD COLUMN updated_at             timestamptz NOT NULL DEFAULT now();

-- --------------------------------------------------------------- api keys --
CREATE TABLE api_keys (
    id           uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    merchant_id  text NOT NULL REFERENCES merchants(id),
    name         text NOT NULL DEFAULT '',
    key_hash     text NOT NULL UNIQUE,
    key_prefix   text NOT NULL,                  -- first characters, to recognise a key without exposing it
    scope        text NOT NULL DEFAULT 'full' CHECK (scope IN ('full','read')),
    created_at   timestamptz NOT NULL DEFAULT now(),
    last_used_at timestamptz,
    revoked_at   timestamptz
);
CREATE INDEX api_keys_merchant_idx ON api_keys(merchant_id);

INSERT INTO api_keys (merchant_id, name, key_hash, key_prefix, scope)
    SELECT id, 'default', api_key_hash, 'pf_...', 'full' FROM merchants;
ALTER TABLE merchants DROP COLUMN api_key_hash;

-- --------------------------------------------------------------- payments --
-- 'refund' payments are payouts back to the original payer, linked to their parent.
ALTER TABLE payments DROP CONSTRAINT payments_kind_check;
ALTER TABLE payments ADD CONSTRAINT payments_kind_check CHECK (kind IN ('collection','payout','refund'));
ALTER TABLE payments
    ADD COLUMN parent_payment_id uuid REFERENCES payments(id),
    ADD COLUMN refunded_amount   bigint NOT NULL DEFAULT 0,
    ADD COLUMN plan_id           text,
    ADD COLUMN origin            text NOT NULL DEFAULT 'api' CHECK (origin IN ('api','auto_duplicate','settlement')),
    ADD CONSTRAINT payments_refunded_range CHECK (refunded_amount >= 0 AND refunded_amount <= amount);
CREATE INDEX payments_parent_idx ON payments(parent_payment_id) WHERE parent_payment_id IS NOT NULL;
-- An automatic duplicate-payment refund can exist at most once per parent payment.
CREATE UNIQUE INDEX payments_auto_refund_uq ON payments(parent_payment_id) WHERE origin = 'auto_duplicate';
CREATE INDEX payments_dup_lookup_idx ON payments(merchant_id, reference, destination)
    WHERE kind = 'collection' AND status = 'succeeded';

-- ------------------------------------------------------------ settlements --
-- One automatic settlement per merchant, currency and day. The settlement is paid out
-- as an ordinary payout payment, so it reuses idempotency, holds, callbacks and recon.
CREATE TABLE settlements (
    id          uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    merchant_id text NOT NULL REFERENCES merchants(id),
    currency    char(3) NOT NULL,
    period_date date NOT NULL,
    amount      bigint NOT NULL DEFAULT 0,
    payment_id  uuid REFERENCES payments(id),
    note        text NOT NULL DEFAULT '',
    created_at  timestamptz NOT NULL DEFAULT now(),
    UNIQUE (merchant_id, currency, period_date)
);

-- --------------------------------------------------------------- invoices --
CREATE TABLE invoices (
    id               uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    merchant_id      text NOT NULL REFERENCES merchants(id),
    period           text NOT NULL CHECK (period ~ '^[0-9]{4}-[0-9]{2}$'),
    plan_id          text NOT NULL,
    currency         char(3) NOT NULL,
    subscription_fee bigint NOT NULL CHECK (subscription_fee >= 0),
    transaction_fees bigint NOT NULL DEFAULT 0,   -- informational: already deducted at source
    status           text NOT NULL DEFAULT 'open' CHECK (status IN ('open','paid','void')),
    attempts         int NOT NULL DEFAULT 0,
    last_attempt_at  timestamptz,
    issued_at        timestamptz NOT NULL DEFAULT now(),
    paid_at          timestamptz,
    UNIQUE (merchant_id, period)
);

-- ------------------------------------------------------------- monitoring --
CREATE TABLE monitoring_alerts (
    id          bigserial PRIMARY KEY,
    merchant_id text NOT NULL REFERENCES merchants(id),
    rule        text NOT NULL,
    severity    text NOT NULL CHECK (severity IN ('low','medium','high')),
    visibility  text NOT NULL DEFAULT 'internal' CHECK (visibility IN ('internal','merchant')),
    action      text NOT NULL CHECK (action IN ('flagged','blocked')),
    status      text NOT NULL DEFAULT 'open' CHECK (status IN ('open','acknowledged','resolved')),
    payment_id  uuid,
    subject     text NOT NULL DEFAULT '',
    detail      text NOT NULL DEFAULT '',
    dedupe_key  text,
    note        text NOT NULL DEFAULT '',
    created_at  timestamptz NOT NULL DEFAULT now(),
    resolved_at timestamptz
);
CREATE UNIQUE INDEX monitoring_alerts_dedupe_uq ON monitoring_alerts(merchant_id, rule, dedupe_key) WHERE dedupe_key IS NOT NULL;
CREATE INDEX monitoring_alerts_open_idx ON monitoring_alerts(created_at DESC) WHERE status = 'open';
CREATE INDEX monitoring_alerts_merchant_idx ON monitoring_alerts(merchant_id, created_at DESC);

-- ------------------------------------------------------------- audit log ---
-- Every privileged action (merchant lifecycle, plan changes, key revocation, alert handling).
CREATE TABLE audit_log (
    id          bigserial PRIMARY KEY,
    at          timestamptz NOT NULL DEFAULT now(),
    actor       text NOT NULL,
    action      text NOT NULL,
    merchant_id text,
    detail      jsonb NOT NULL DEFAULT '{}'
);
CREATE INDEX audit_log_merchant_idx ON audit_log(merchant_id, at DESC);
CREATE TRIGGER audit_log_immutable BEFORE UPDATE OR DELETE ON audit_log
    FOR EACH ROW EXECUTE FUNCTION ledger_immutable();
