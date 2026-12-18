package store

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/arifintahu/stablepay-demo/internal/invoice"
	"github.com/arifintahu/stablepay-demo/internal/money"
)

type Merchant struct {
	ID            uuid.UUID
	Name          string
	WebhookURL    string
	WebhookSecret string
	CreatedAt     time.Time
}

type Token struct {
	ID       string
	Chain    string
	Symbol   string
	Contract string
	Decimals int
}

type Invoice struct {
	ID              uuid.UUID
	MerchantID      uuid.UUID
	Token           Token
	Amount          money.Amount
	DepositAddress  string
	DerivationIndex int64
	Status          invoice.Status
	PaidOnTime      money.Amount
	PaidLate        money.Amount
	ExpiresAt       time.Time
	IdempotencyKey  string
	CreatedAt       time.Time
	UpdatedAt       time.Time
}

// ---- merchants ----

func (q Q) CreateMerchant(ctx context.Context, name string, apiKeyHash []byte, webhookURL, webhookSecret string) (Merchant, error) {
	m := Merchant{ID: uuid.New(), Name: name, WebhookURL: webhookURL, WebhookSecret: webhookSecret}
	err := q.db.QueryRow(ctx, `
		INSERT INTO merchants (id, name, api_key_hash, webhook_url, webhook_secret)
		VALUES ($1, $2, $3, NULLIF($4, ''), $5) RETURNING created_at`,
		m.ID, name, apiKeyHash, webhookURL, webhookSecret).Scan(&m.CreatedAt)
	return m, err
}

const merchantCols = `id, name, coalesce(webhook_url, ''), webhook_secret, created_at`

func scanMerchant(row pgx.Row) (Merchant, error) {
	var m Merchant
	err := row.Scan(&m.ID, &m.Name, &m.WebhookURL, &m.WebhookSecret, &m.CreatedAt)
	return m, notFound(err)
}

func (q Q) MerchantByAPIKeyHash(ctx context.Context, hash []byte) (Merchant, error) {
	return scanMerchant(q.db.QueryRow(ctx, `SELECT `+merchantCols+` FROM merchants WHERE api_key_hash = $1`, hash))
}

func (q Q) Merchant(ctx context.Context, id uuid.UUID) (Merchant, error) {
	return scanMerchant(q.db.QueryRow(ctx, `SELECT `+merchantCols+` FROM merchants WHERE id = $1`, id))
}

func (q Q) SetWebhook(ctx context.Context, merchantID uuid.UUID, url, secret string) error {
	tag, err := q.db.Exec(ctx, `UPDATE merchants SET webhook_url = $2, webhook_secret = $3 WHERE id = $1`, merchantID, url, secret)
	if err == nil && tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return err
}

// ---- tokens ----

// UpsertToken registers a token from configuration at startup.
func (q Q) UpsertToken(ctx context.Context, t Token) error {
	_, err := q.db.Exec(ctx, `
		INSERT INTO tokens (id, chain, symbol, contract, decimals) VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (id) DO UPDATE SET contract = EXCLUDED.contract, decimals = EXCLUDED.decimals`,
		t.ID, t.Chain, t.Symbol, t.Contract, t.Decimals)
	return err
}

func (q Q) Tokens(ctx context.Context, chain string) ([]Token, error) {
	rows, err := q.db.Query(ctx, `SELECT id, chain, symbol, contract, decimals FROM tokens WHERE chain = $1 ORDER BY id`, chain)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Token, error) {
		var t Token
		err := r.Scan(&t.ID, &t.Chain, &t.Symbol, &t.Contract, &t.Decimals)
		return t, err
	})
}

// ---- invoices ----

// NextDerivationIndex reserves a never-used HD index. Gaps (from failed
// inserts) are harmless; reuse would not be.
func (q Q) NextDerivationIndex(ctx context.Context) (int64, error) {
	var n int64
	err := q.db.QueryRow(ctx, `SELECT nextval('deposit_index_seq')`).Scan(&n)
	return n, err
}

// ErrIdempotencyConflict: the key was used before for a different request.
var ErrIdempotencyConflict = errors.New("store: idempotency key reused with different parameters")

// CreateInvoice inserts an invoice. With an idempotency key that was already
// used, it returns the existing invoice (created=false) if the parameters
// match, or ErrIdempotencyConflict if they do not.
func (q Q) CreateInvoice(ctx context.Context, inv Invoice) (out Invoice, created bool, err error) {
	var key any
	if inv.IdempotencyKey != "" {
		key = inv.IdempotencyKey
	}
	var id uuid.UUID
	err = q.db.QueryRow(ctx, `
		INSERT INTO invoices (id, merchant_id, token_id, amount, deposit_address, derivation_index, expires_at, idempotency_key)
		VALUES ($1, $2, $3, $4::numeric, $5, $6, $7, $8)
		ON CONFLICT (merchant_id, idempotency_key) DO NOTHING
		RETURNING id`,
		inv.ID, inv.MerchantID, inv.Token.ID, inv.Amount.String(), inv.DepositAddress, inv.DerivationIndex,
		inv.ExpiresAt, key).Scan(&id)
	if err == nil {
		out, err = q.Invoice(ctx, id)
		return out, true, err
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return Invoice{}, false, err
	}
	// Conflict on the idempotency key: return the original.
	out, err = scanInvoice(q.db.QueryRow(ctx, invoiceSelect+` WHERE i.merchant_id = $1 AND i.idempotency_key = $2`,
		inv.MerchantID, inv.IdempotencyKey))
	if err != nil {
		return Invoice{}, false, err
	}
	if out.Token.ID != inv.Token.ID || out.Amount.Cmp(inv.Amount) != 0 {
		return Invoice{}, false, ErrIdempotencyConflict
	}
	return out, false, nil
}

const invoiceSelect = `
	SELECT i.id, i.merchant_id, t.id, t.chain, t.symbol, t.contract, t.decimals,
	       i.amount::text, i.deposit_address, i.derivation_index, i.status,
	       i.paid_on_time::text, i.paid_late::text, i.expires_at, coalesce(i.idempotency_key, ''),
	       i.created_at, i.updated_at
	FROM invoices i JOIN tokens t ON t.id = i.token_id`

func scanInvoice(row pgx.Row) (Invoice, error) {
	var i Invoice
	err := row.Scan(&i.ID, &i.MerchantID, &i.Token.ID, &i.Token.Chain, &i.Token.Symbol, &i.Token.Contract, &i.Token.Decimals,
		&i.Amount, &i.DepositAddress, &i.DerivationIndex, &i.Status,
		&i.PaidOnTime, &i.PaidLate, &i.ExpiresAt, &i.IdempotencyKey, &i.CreatedAt, &i.UpdatedAt)
	return i, notFound(err)
}

func (q Q) Invoice(ctx context.Context, id uuid.UUID) (Invoice, error) {
	return scanInvoice(q.db.QueryRow(ctx, invoiceSelect+` WHERE i.id = $1`, id))
}

// InvoiceForUpdate locks the invoice row for the rest of the transaction.
func (q Q) InvoiceForUpdate(ctx context.Context, id uuid.UUID) (Invoice, error) {
	return scanInvoice(q.db.QueryRow(ctx, invoiceSelect+` WHERE i.id = $1 FOR UPDATE OF i`, id))
}

// DepositTargets maps each of the given addresses that belongs to an invoice
// to that invoice's id.
func (q Q) DepositTargets(ctx context.Context, addresses []string) (map[string]uuid.UUID, error) {
	rows, err := q.db.Query(ctx, `SELECT deposit_address, id FROM invoices WHERE deposit_address = ANY($1)`, addresses)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]uuid.UUID{}
	for rows.Next() {
		var a string
		var id uuid.UUID
		if err := rows.Scan(&a, &id); err != nil {
			return nil, err
		}
		out[a] = id
	}
	return out, rows.Err()
}

// OpenInvoicesExpiredBy lists pending/detected invoices whose expiry is at or
// before t (chain time), so the watcher can evaluate them.
func (q Q) OpenInvoicesExpiredBy(ctx context.Context, t time.Time) ([]uuid.UUID, error) {
	rows, err := q.db.Query(ctx, `SELECT id FROM invoices WHERE status IN ('pending', 'detected') AND expires_at < $1`, t)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
}

// AllDepositAddresses lists every deposit address, for reconciliation.
func (q Q) AllDepositAddresses(ctx context.Context) ([]string, error) {
	rows, err := q.db.Query(ctx, `SELECT deposit_address FROM invoices ORDER BY derivation_index`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// UpdateInvoiceState stores a new status and totals. The WHERE on the old
// status makes a concurrent writer fail loudly instead of overwriting.
func (q Q) UpdateInvoiceState(ctx context.Context, id uuid.UUID, from, to invoice.Status, paidOnTime, paidLate money.Amount) error {
	tag, err := q.db.Exec(ctx, `
		UPDATE invoices SET status = $3, paid_on_time = $4::numeric, paid_late = $5::numeric, updated_at = now()
		WHERE id = $1 AND status = $2`, id, from, to, paidOnTime.String(), paidLate.String())
	if err == nil && tag.RowsAffected() != 1 {
		return errors.New("store: invoice status changed concurrently")
	}
	return err
}
