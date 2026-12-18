-- Amounts are NUMERIC(78,0): integers wide enough for any uint256. No floats.

CREATE TABLE merchants (
    id             uuid PRIMARY KEY,
    name           text        NOT NULL,
    api_key_hash   bytea       NOT NULL UNIQUE, -- sha256 of the key; the key is shown once
    webhook_url    text,
    webhook_secret text        NOT NULL,        -- needed in plaintext to sign; encrypt at rest in production
    created_at     timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE tokens (
    id       text PRIMARY KEY,                  -- '<chain>:<symbol>', e.g. 'evm:31337:USDT'
    chain    text     NOT NULL,
    symbol   text     NOT NULL,
    contract text     NOT NULL,
    decimals smallint NOT NULL CHECK (decimals BETWEEN 0 AND 36),
    UNIQUE (chain, contract),
    UNIQUE (chain, symbol)
);

-- One index per invoice, never reused: a late payment to an old invoice's
-- address must never be credited to a new invoice.
CREATE SEQUENCE deposit_index_seq MINVALUE 0 START 0 MAXVALUE 2147483647 NO CYCLE;

CREATE TABLE invoices (
    id               uuid PRIMARY KEY,
    merchant_id      uuid           NOT NULL REFERENCES merchants (id),
    token_id         text           NOT NULL REFERENCES tokens (id),
    amount           numeric(78, 0) NOT NULL CHECK (amount > 0),
    deposit_address  text           NOT NULL UNIQUE,
    derivation_index bigint         NOT NULL UNIQUE,
    status           text           NOT NULL DEFAULT 'pending' CHECK (status IN
                         ('pending', 'detected', 'confirmed', 'overpaid', 'underpaid', 'expired', 'late_paid')),
    paid_on_time     numeric(78, 0) NOT NULL DEFAULT 0 CHECK (paid_on_time >= 0),
    paid_late        numeric(78, 0) NOT NULL DEFAULT 0 CHECK (paid_late >= 0),
    expires_at       timestamptz    NOT NULL,
    idempotency_key  text,
    created_at       timestamptz    NOT NULL DEFAULT now(),
    updated_at       timestamptz    NOT NULL DEFAULT now(),
    UNIQUE (merchant_id, idempotency_key)
);
CREATE INDEX invoices_open_by_expiry ON invoices (expires_at) WHERE status IN ('pending', 'detected');

-- Every Transfer log into a deposit address, including ones later orphaned
-- by a reorg (kept for audit). A log is identified by its block hash and
-- index: after a reorg the same transaction can reappear in another block.
CREATE TABLE transfers (
    id           bigserial PRIMARY KEY,
    chain        text           NOT NULL,
    block_number bigint         NOT NULL,
    block_hash   text           NOT NULL,
    block_time   timestamptz    NOT NULL,
    tx_hash      text           NOT NULL,
    log_index    integer        NOT NULL,
    token_id     text           NOT NULL REFERENCES tokens (id),
    from_address text           NOT NULL,
    to_address   text           NOT NULL,
    amount       numeric(78, 0) NOT NULL CHECK (amount > 0),
    invoice_id   uuid           NOT NULL REFERENCES invoices (id),
    state        text           NOT NULL DEFAULT 'seen' CHECK (state IN ('seen', 'confirmed', 'orphaned')),
    created_at   timestamptz    NOT NULL DEFAULT now(),
    UNIQUE (chain, block_hash, log_index)
);
CREATE INDEX transfers_by_invoice ON transfers (invoice_id);
CREATE INDEX transfers_unconfirmed ON transfers (chain, block_number) WHERE state = 'seen';

-- Last processed block per chain: the watcher resumes from here after a restart.
CREATE TABLE chain_cursor (
    chain      text PRIMARY KEY,
    last_block bigint      NOT NULL,
    last_hash  text        NOT NULL,
    updated_at timestamptz NOT NULL DEFAULT now()
);

-- Hashes of recent processed blocks, to detect reorgs.
CREATE TABLE chain_blocks (
    chain       text   NOT NULL,
    number      bigint NOT NULL,
    hash        text   NOT NULL,
    parent_hash text   NOT NULL,
    PRIMARY KEY (chain, number)
);

-- Double-entry ledger. One journal per confirmed transfer (the UNIQUE makes
-- posting idempotent); its entries must balance; nothing is ever updated or
-- deleted.
CREATE TABLE ledger_accounts (
    id       bigserial PRIMARY KEY,
    code     text NOT NULL UNIQUE, -- asset:deposit:<token>:<address> | liability:merchant:<id>:<token>
    kind     text NOT NULL CHECK (kind IN ('asset', 'liability')),
    token_id text NOT NULL REFERENCES tokens (id)
);

CREATE TABLE ledger_journals (
    id          bigserial PRIMARY KEY,
    transfer_id bigint      NOT NULL UNIQUE REFERENCES transfers (id),
    invoice_id  uuid        NOT NULL REFERENCES invoices (id),
    memo        text        NOT NULL,
    created_at  timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE ledger_entries (
    id         bigserial PRIMARY KEY,
    journal_id bigint         NOT NULL REFERENCES ledger_journals (id),
    account_id bigint         NOT NULL REFERENCES ledger_accounts (id),
    direction  char(1)        NOT NULL CHECK (direction IN ('D', 'C')),
    amount     numeric(78, 0) NOT NULL CHECK (amount > 0)
);
CREATE INDEX ledger_entries_by_account ON ledger_entries (account_id);
CREATE INDEX ledger_entries_by_journal ON ledger_entries (journal_id);

-- Checked at commit, so a journal's entries can be inserted one by one.
CREATE FUNCTION ledger_check_balanced() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    d numeric;
    c numeric;
BEGIN
    SELECT coalesce(sum(amount) FILTER (WHERE direction = 'D'), 0),
           coalesce(sum(amount) FILTER (WHERE direction = 'C'), 0)
      INTO d, c
      FROM ledger_entries WHERE journal_id = NEW.journal_id;
    IF d <> c THEN
        RAISE EXCEPTION 'ledger journal % is unbalanced: debits %, credits %', NEW.journal_id, d, c;
    END IF;
    RETURN NULL;
END $$;

CREATE CONSTRAINT TRIGGER ledger_entries_balanced
    AFTER INSERT ON ledger_entries
    DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW EXECUTE FUNCTION ledger_check_balanced();

CREATE FUNCTION ledger_append_only() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION 'the ledger is append-only: % on % is not allowed', TG_OP, TG_TABLE_NAME;
END $$;

CREATE TRIGGER ledger_entries_append_only BEFORE UPDATE OR DELETE ON ledger_entries
    FOR EACH ROW EXECUTE FUNCTION ledger_append_only();
CREATE TRIGGER ledger_journals_append_only BEFORE UPDATE OR DELETE ON ledger_journals
    FOR EACH ROW EXECUTE FUNCTION ledger_append_only();

-- Transactional outbox: an event row is written in the same transaction as
-- the status change it describes, so no change is ever lost or announced
-- without happening. The id is the idempotency key receivers dedupe on.
CREATE TABLE events (
    id          uuid PRIMARY KEY,
    seq         bigserial   NOT NULL UNIQUE,  -- insertion order, also within one transaction
    merchant_id uuid        NOT NULL REFERENCES merchants (id),
    invoice_id  uuid        NOT NULL REFERENCES invoices (id),
    type        text        NOT NULL,
    payload     jsonb       NOT NULL,
    created_at  timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX events_by_invoice ON events (invoice_id, seq);

CREATE TABLE webhook_deliveries (
    event_id         uuid PRIMARY KEY REFERENCES events (id),
    status           text        NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'delivered', 'failed')),
    attempts         integer     NOT NULL DEFAULT 0,
    next_attempt_at  timestamptz NOT NULL DEFAULT now(),
    last_status_code integer,
    last_error       text,
    delivered_at     timestamptz
);
CREATE INDEX webhook_deliveries_due ON webhook_deliveries (next_attempt_at) WHERE status = 'pending';
