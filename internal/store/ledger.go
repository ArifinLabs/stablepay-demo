package store

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/arifintahu/stablepay-demo/internal/money"
)

type Entry struct {
	AccountCode string
	AccountKind string // asset | liability
	TokenID     string
	Direction   byte // 'D' or 'C'
	Amount      money.Amount
}

// PostJournal writes one balanced journal for a transfer. If the transfer was
// already posted it does nothing and returns posted=false. The database
// rejects the commit if debits and credits differ.
func (q Q) PostJournal(ctx context.Context, transferID int64, invoiceID uuid.UUID, memo string, entries []Entry) (posted bool, err error) {
	var journalID int64
	err = q.db.QueryRow(ctx, `
		INSERT INTO ledger_journals (transfer_id, invoice_id, memo) VALUES ($1, $2, $3)
		ON CONFLICT (transfer_id) DO NOTHING RETURNING id`, transferID, invoiceID, memo).Scan(&journalID)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	for _, e := range entries {
		var accountID int64
		err := q.db.QueryRow(ctx, `
			INSERT INTO ledger_accounts (code, kind, token_id) VALUES ($1, $2, $3)
			ON CONFLICT (code) DO UPDATE SET code = EXCLUDED.code RETURNING id`,
			e.AccountCode, e.AccountKind, e.TokenID).Scan(&accountID)
		if err != nil {
			return false, err
		}
		if _, err := q.db.Exec(ctx, `
			INSERT INTO ledger_entries (journal_id, account_id, direction, amount) VALUES ($1, $2, $3, $4::numeric)`,
			journalID, accountID, string(e.Direction), e.Amount.String()); err != nil {
			return false, err
		}
	}
	return true, nil
}

// AccountBalanceAt returns debits minus credits on an account, counting only
// journals whose transfer is in a block at or below block. For an asset
// account that is what the chain should show at that block.
func (q Q) AccountBalanceAt(ctx context.Context, code string, block uint64) (money.Amount, error) {
	var bal money.Amount
	err := q.db.QueryRow(ctx, `
		SELECT coalesce(sum(CASE e.direction WHEN 'D' THEN e.amount ELSE -e.amount END), 0)::text
		FROM ledger_entries e
		JOIN ledger_accounts a ON a.id = e.account_id
		JOIN ledger_journals j ON j.id = e.journal_id
		JOIN transfers t ON t.id = j.transfer_id
		WHERE a.code = $1 AND t.block_number <= $2`, code, block).Scan(&bal)
	return bal, err
}

// TrialBalance sums all debits and all credits; they must be equal.
func (q Q) TrialBalance(ctx context.Context) (debits, credits money.Amount, err error) {
	err = q.db.QueryRow(ctx, `
		SELECT coalesce(sum(amount) FILTER (WHERE direction = 'D'), 0)::text,
		       coalesce(sum(amount) FILTER (WHERE direction = 'C'), 0)::text
		FROM ledger_entries`).Scan(&debits, &credits)
	return debits, credits, err
}
