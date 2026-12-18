package store

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/ArifinLabs/stablepay-demo/internal/money"
)

// ---- cursor and recent blocks ----

type Cursor struct {
	Block uint64
	Hash  string
}

// Cursor returns the last processed block, or ErrNotFound on first start.
func (q Q) Cursor(ctx context.Context, chain string) (Cursor, error) {
	var c Cursor
	err := q.db.QueryRow(ctx, `SELECT last_block, last_hash FROM chain_cursor WHERE chain = $1`, chain).Scan(&c.Block, &c.Hash)
	return c, notFound(err)
}

func (q Q) SetCursor(ctx context.Context, chain string, c Cursor) error {
	_, err := q.db.Exec(ctx, `
		INSERT INTO chain_cursor (chain, last_block, last_hash) VALUES ($1, $2, $3)
		ON CONFLICT (chain) DO UPDATE SET last_block = $2, last_hash = $3, updated_at = now()`,
		chain, c.Block, c.Hash)
	return err
}

type BlockRow struct {
	Number     uint64
	Hash       string
	ParentHash string
}

func (q Q) SaveBlock(ctx context.Context, chain string, b BlockRow) error {
	_, err := q.db.Exec(ctx, `
		INSERT INTO chain_blocks (chain, number, hash, parent_hash) VALUES ($1, $2, $3, $4)
		ON CONFLICT (chain, number) DO UPDATE SET hash = $3, parent_hash = $4`,
		chain, b.Number, b.Hash, b.ParentHash)
	return err
}

// RecentBlocks returns stored blocks from the newest down, at most limit.
func (q Q) RecentBlocks(ctx context.Context, chain string, limit int) ([]BlockRow, error) {
	rows, err := q.db.Query(ctx, `
		SELECT number, hash, parent_hash FROM chain_blocks WHERE chain = $1 ORDER BY number DESC LIMIT $2`, chain, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (BlockRow, error) {
		var b BlockRow
		err := r.Scan(&b.Number, &b.Hash, &b.ParentHash)
		return b, err
	})
}

// DeleteBlocksAbove forgets blocks above n (they were reorged out) and
// prunes blocks below keepFrom (outside the reorg window).
func (q Q) DeleteBlocksAbove(ctx context.Context, chain string, n uint64) error {
	_, err := q.db.Exec(ctx, `DELETE FROM chain_blocks WHERE chain = $1 AND number > $2`, chain, n)
	return err
}

func (q Q) PruneBlocksBelow(ctx context.Context, chain string, n uint64) error {
	_, err := q.db.Exec(ctx, `DELETE FROM chain_blocks WHERE chain = $1 AND number < $2`, chain, n)
	return err
}

// ---- transfers ----

type TransferRow struct {
	ID          int64
	Chain       string
	BlockNumber uint64
	BlockHash   string
	BlockTime   time.Time
	TxHash      string
	LogIndex    uint
	TokenID     string
	From        string
	To          string
	Amount      money.Amount
	InvoiceID   uuid.UUID
	State       string
}

// InsertTransfer records a transfer once; replays after a crash are no-ops.
// It returns inserted=false if the log was already recorded.
func (q Q) InsertTransfer(ctx context.Context, t TransferRow) (inserted bool, err error) {
	tag, err := q.db.Exec(ctx, `
		INSERT INTO transfers (chain, block_number, block_hash, block_time, tx_hash, log_index, token_id,
		                       from_address, to_address, amount, invoice_id)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10::numeric, $11)
		ON CONFLICT (chain, block_hash, log_index) DO NOTHING`,
		t.Chain, t.BlockNumber, t.BlockHash, t.BlockTime, t.TxHash, t.LogIndex, t.TokenID,
		t.From, t.To, t.Amount.String(), t.InvoiceID)
	return err == nil && tag.RowsAffected() == 1, err
}

// CountConfirmedAbove counts confirmed transfers in blocks above n. Non-zero
// during a reorg means the reorg is deeper than the confirmation depth.
func (q Q) CountConfirmedAbove(ctx context.Context, chain string, n uint64) (int, error) {
	var c int
	err := q.db.QueryRow(ctx, `
		SELECT count(*) FROM transfers WHERE chain = $1 AND block_number > $2 AND state = 'confirmed'`, chain, n).Scan(&c)
	return c, err
}

// OrphanAbove marks unconfirmed transfers in blocks above n as orphaned and
// returns the invoices they belonged to.
func (q Q) OrphanAbove(ctx context.Context, chain string, n uint64) ([]uuid.UUID, error) {
	rows, err := q.db.Query(ctx, `
		UPDATE transfers SET state = 'orphaned'
		WHERE chain = $1 AND block_number > $2 AND state = 'seen'
		RETURNING invoice_id`, chain, n)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
}

const transferCols = `id, chain, block_number, block_hash, block_time, tx_hash, log_index, token_id,
	from_address, to_address, amount::text, invoice_id, state`

func scanTransfer(r pgx.CollectableRow) (TransferRow, error) {
	var t TransferRow
	err := r.Scan(&t.ID, &t.Chain, &t.BlockNumber, &t.BlockHash, &t.BlockTime, &t.TxHash, &t.LogIndex, &t.TokenID,
		&t.From, &t.To, &t.Amount, &t.InvoiceID, &t.State)
	return t, err
}

// ConfirmUpTo marks seen transfers in blocks <= n as confirmed and returns them.
func (q Q) ConfirmUpTo(ctx context.Context, chain string, n uint64) ([]TransferRow, error) {
	rows, err := q.db.Query(ctx, `
		UPDATE transfers SET state = 'confirmed'
		WHERE chain = $1 AND block_number <= $2 AND state = 'seen'
		RETURNING `+transferCols, chain, n)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, scanTransfer)
}

// LiveTransfers returns an invoice's transfers that are not orphaned.
func (q Q) LiveTransfers(ctx context.Context, invoiceID uuid.UUID) ([]TransferRow, error) {
	rows, err := q.db.Query(ctx, `
		SELECT `+transferCols+` FROM transfers
		WHERE invoice_id = $1 AND state <> 'orphaned' ORDER BY block_number, log_index`, invoiceID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, scanTransfer)
}
