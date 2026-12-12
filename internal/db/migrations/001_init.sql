-- PayFlow schema. All money is stored as integer minor units (e.g. KES cents).

CREATE TABLE merchants (
    id           text PRIMARY KEY,
    name         text NOT NULL,
    api_key_hash text NOT NULL UNIQUE,
    created_at   timestamptz NOT NULL DEFAULT now()
);

-- ---------------------------------------------------------------- ledger --
-- balance = SUM(ledger_entries.amount) for the account. Debits are positive,
-- credits negative. "Natural" balance flips the sign for credit-normal accounts.
CREATE TABLE accounts (
    id              bigserial PRIMARY KEY,
    code            text NOT NULL UNIQUE,
    name            text NOT NULL,
    type            text NOT NULL CHECK (type IN ('asset','liability','equity','revenue','expense')),
    normal_side     char(1) NOT NULL CHECK (normal_side IN ('D','C')),
    currency        char(3) NOT NULL,
    allow_overdraft boolean NOT NULL DEFAULT false,
    balance         bigint NOT NULL DEFAULT 0,
    created_at      timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE ledger_transactions (
    id          uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    reference   text NOT NULL UNIQUE,          -- natural idempotency key for postings
    description text NOT NULL,
    reverses_id uuid UNIQUE REFERENCES ledger_transactions(id),
    created_at  timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE ledger_entries (
    id             bigserial PRIMARY KEY,
    transaction_id uuid   NOT NULL REFERENCES ledger_transactions(id),
    account_id     bigint NOT NULL REFERENCES accounts(id),
    amount         bigint NOT NULL CHECK (amount <> 0),
    created_at     timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX ledger_entries_account_idx ON ledger_entries(account_id);
CREATE INDEX ledger_entries_tx_idx      ON ledger_entries(transaction_id);

-- Every transaction must sum to zero. Checked at COMMIT so entries can be
-- inserted one by one; a bug in application code cannot commit an unbalanced tx.
CREATE FUNCTION ledger_check_balanced() RETURNS trigger AS $$
DECLARE total bigint;
BEGIN
    SELECT COALESCE(SUM(amount), 0) INTO total
      FROM ledger_entries WHERE transaction_id = NEW.transaction_id;
    IF total <> 0 THEN
        RAISE EXCEPTION 'ledger transaction % is unbalanced (sum=%)', NEW.transaction_id, total
            USING ERRCODE = '23514';
    END IF;
    RETURN NULL;
END $$ LANGUAGE plpgsql;

CREATE CONSTRAINT TRIGGER ledger_entries_balanced
    AFTER INSERT ON ledger_entries
    DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW EXECUTE FUNCTION ledger_check_balanced();

-- The ledger is append-only. Corrections are made with reversing transactions.
CREATE FUNCTION ledger_immutable() RETURNS trigger AS $$
BEGIN
    RAISE EXCEPTION 'ledger rows are immutable (% on %)', TG_OP, TG_TABLE_NAME
        USING ERRCODE = '55000';
END $$ LANGUAGE plpgsql;

CREATE TRIGGER ledger_entries_immutable BEFORE UPDATE OR DELETE ON ledger_entries
    FOR EACH ROW EXECUTE FUNCTION ledger_immutable();
CREATE TRIGGER ledger_transactions_immutable BEFORE UPDATE OR DELETE ON ledger_transactions
    FOR EACH ROW EXECUTE FUNCTION ledger_immutable();

-- -------------------------------------------------------------- payments --
CREATE TABLE payments (
    id               uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    merchant_id      text   NOT NULL REFERENCES merchants(id),
    kind             text   NOT NULL CHECK (kind IN ('collection','payout')),
    provider         text   NOT NULL,
    amount           bigint NOT NULL CHECK (amount > 0),
    fee              bigint NOT NULL DEFAULT 0 CHECK (fee >= 0),
    currency         char(3) NOT NULL,
    destination      text   NOT NULL,           -- msisdn or bank account number
    reference        text   NOT NULL DEFAULT '',
    description      text   NOT NULL DEFAULT '',
    status           text   NOT NULL CHECK (status IN ('pending','processing','succeeded','failed','reversed')),
    provider_ref     text,
    provider_receipt text,
    failure_reason   text,
    attempts         int    NOT NULL DEFAULT 0,
    next_action_at   timestamptz NOT NULL DEFAULT now(),
    settled_at       timestamptz,
    created_at       timestamptz NOT NULL DEFAULT now(),
    updated_at       timestamptz NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX payments_provider_ref_uq ON payments(provider, provider_ref) WHERE provider_ref IS NOT NULL;
CREATE INDEX payments_work_idx     ON payments(next_action_at) WHERE status IN ('pending','processing');
CREATE INDEX payments_merchant_idx ON payments(merchant_id, created_at DESC);
CREATE INDEX payments_settled_idx  ON payments(provider, settled_at) WHERE settled_at IS NOT NULL;

CREATE TABLE payment_events (
    id          bigserial PRIMARY KEY,
    payment_id  uuid NOT NULL REFERENCES payments(id),
    from_status text,
    to_status   text NOT NULL,
    reason      text NOT NULL DEFAULT '',
    created_at  timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX payment_events_payment_idx ON payment_events(payment_id);

-- Response bodies are stored as text (not jsonb) so replays are byte-identical.
CREATE TABLE idempotency_keys (
    merchant_id     text NOT NULL REFERENCES merchants(id),
    key             text NOT NULL,
    request_hash    text NOT NULL,
    response_status int  NOT NULL DEFAULT 0,
    response_body   text NOT NULL DEFAULT '',
    payment_id      uuid,
    created_at      timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, key)
);

-- Inbox: every provider callback is persisted before it is processed.
CREATE TABLE provider_callbacks (
    id           bigserial PRIMARY KEY,
    provider     text   NOT NULL,
    provider_ref text   NOT NULL,
    status       text   NOT NULL,
    receipt      text   NOT NULL DEFAULT '',
    amount       bigint NOT NULL DEFAULT 0,
    reason       text   NOT NULL DEFAULT '',
    raw          text   NOT NULL,
    result       text,
    processed_at timestamptz,
    received_at  timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX provider_callbacks_unprocessed_idx ON provider_callbacks(id) WHERE processed_at IS NULL;

-- --------------------------------------------------------------- webhooks --
CREATE TABLE webhook_endpoints (
    id          uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    merchant_id text NOT NULL REFERENCES merchants(id),
    url         text NOT NULL,
    secret      text NOT NULL,
    active      boolean NOT NULL DEFAULT true,
    created_at  timestamptz NOT NULL DEFAULT now()
);

-- Transactional outbox: rows are written in the same DB transaction as the
-- state change that caused them, so an event exists if and only if the change committed.
CREATE TABLE webhook_events (
    id          uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    merchant_id text  NOT NULL REFERENCES merchants(id),
    type        text  NOT NULL,
    payload     jsonb NOT NULL,
    created_at  timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE webhook_deliveries (
    id              uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    event_id        uuid NOT NULL REFERENCES webhook_events(id),
    endpoint_id     uuid NOT NULL REFERENCES webhook_endpoints(id),
    status          text NOT NULL DEFAULT 'pending' CHECK (status IN ('pending','delivered','dead')),
    attempts        int  NOT NULL DEFAULT 0,
    next_attempt_at timestamptz NOT NULL DEFAULT now(),
    last_error      text,
    last_status     int,
    delivered_at    timestamptz,
    created_at      timestamptz NOT NULL DEFAULT now(),
    UNIQUE (event_id, endpoint_id)
);
CREATE INDEX webhook_deliveries_due_idx ON webhook_deliveries(next_attempt_at) WHERE status = 'pending';

-- --------------------------------------------------------- reconciliation --
CREATE TABLE statement_lines (
    id           bigserial PRIMARY KEY,
    provider     text   NOT NULL,
    batch        text   NOT NULL,
    line_no      int    NOT NULL,
    provider_ref text   NOT NULL,
    receipt      text   NOT NULL DEFAULT '',
    amount       bigint NOT NULL,
    currency     char(3) NOT NULL,
    occurred_at  timestamptz NOT NULL,
    UNIQUE (provider, batch, line_no)
);
CREATE INDEX statement_lines_ref_idx ON statement_lines(provider, provider_ref);

CREATE TABLE recon_runs (
    id                bigserial PRIMARY KEY,
    provider          text NOT NULL,
    window_start      timestamptz NOT NULL,
    window_end        timestamptz NOT NULL,
    payments_checked  int NOT NULL DEFAULT 0,
    lines_checked     int NOT NULL DEFAULT 0,
    new_discrepancies int NOT NULL DEFAULT 0,
    ledger_ok         boolean NOT NULL DEFAULT true,
    started_at        timestamptz NOT NULL DEFAULT now(),
    finished_at       timestamptz
);

CREATE TABLE discrepancies (
    id              bigserial PRIMARY KEY,
    run_id          bigint REFERENCES recon_runs(id),
    provider        text NOT NULL,
    kind            text NOT NULL,
    subject         text NOT NULL,              -- provider_ref or payment id; dedupes re-runs
    payment_id      uuid,
    provider_ref    text,
    ledger_amount   bigint,
    provider_amount bigint,
    detail          text NOT NULL DEFAULT '',
    resolved        boolean NOT NULL DEFAULT false,
    created_at      timestamptz NOT NULL DEFAULT now(),
    UNIQUE (provider, kind, subject)
);
