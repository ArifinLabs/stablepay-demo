// Package watcher follows token transfers into deposit addresses.
//
// One tick:
//
//  1. Read the chain head and our cursor (the last processed block).
//  2. Reorg check: walk back through the stored hashes of recent blocks until
//     one still matches the chain. If the newest one does not, the blocks
//     above the match were replaced.
//  3. Fetch Transfer logs for the next batch of blocks and the headers we
//     need (block times, hashes for the reorg window).
//  4. In ONE database transaction: orphan transfers from replaced blocks,
//     record new transfers, confirm transfers that are deep enough and post
//     them to the ledger, re-evaluate every affected invoice, write events,
//     save block hashes and advance the cursor.
//
// Because step 4 is atomic and every write is idempotent, a crash at any
// point just means the next tick redoes the batch.
package watcher

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/ArifinLabs/stablepay-demo/internal/chain"
	"github.com/ArifinLabs/stablepay-demo/internal/invoice"
	"github.com/ArifinLabs/stablepay-demo/internal/ledger"
	"github.com/ArifinLabs/stablepay-demo/internal/store"
	"github.com/ArifinLabs/stablepay-demo/internal/view"
)

// ErrHalt means the chain contradicts data we already treated as final
// (a reorg deeper than the confirmation depth or the reorg window). The
// watcher stops rather than guess; an operator must investigate.
var ErrHalt = errors.New("watcher: halted")

type Config struct {
	Confirmations uint64        // a transfer is final at this many confirmations (>= 1)
	ReorgWindow   uint64        // recent block hashes kept for reorg checks (>= Confirmations)
	BatchSize     uint64        // blocks per getLogs call
	PollInterval  time.Duration // sleep when caught up
	StartBlock    int64         // first block to scan on first start; -1 = current head
}

func (c Config) Validate() error {
	switch {
	case c.Confirmations < 1:
		return errors.New("watcher: confirmations must be at least 1")
	case c.ReorgWindow < c.Confirmations:
		return errors.New("watcher: reorg window must be at least the confirmation depth")
	case c.BatchSize < 1:
		return errors.New("watcher: batch size must be at least 1")
	case c.PollInterval <= 0:
		return errors.New("watcher: poll interval must be positive")
	}
	return nil
}

type Watcher struct {
	chain     chain.Chain
	st        *store.Store
	cfg       Config
	tokens    map[string]store.Token // by contract
	contracts []string
	log       *slog.Logger
	now       func() time.Time
}

func New(c chain.Chain, st *store.Store, tokens []store.Token, cfg Config, log *slog.Logger) (*Watcher, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	w := &Watcher{chain: c, st: st, cfg: cfg, tokens: map[string]store.Token{}, log: log, now: time.Now}
	for _, t := range tokens {
		w.tokens[t.Contract] = t
		w.contracts = append(w.contracts, t.Contract)
	}
	if len(w.contracts) == 0 {
		return nil, errors.New("watcher: no tokens configured")
	}
	return w, nil
}

// Run ticks until ctx is cancelled. It holds a Postgres advisory lock so a
// second watcher for the same chain waits instead of double-processing.
func (w *Watcher) Run(ctx context.Context) error {
	lockKey := "stablepay:watcher:" + w.chain.ID()
	for {
		ok, err := w.st.WithLock(ctx, lockKey, func() error { return w.loop(ctx) })
		if ctx.Err() != nil {
			return nil
		}
		if err != nil {
			return err
		}
		if !ok {
			w.log.Info("another watcher holds the lock; waiting", "chain", w.chain.ID())
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(w.cfg.PollInterval):
		}
	}
}

func (w *Watcher) loop(ctx context.Context) error {
	for {
		caughtUp, err := w.Tick(ctx)
		switch {
		case ctx.Err() != nil:
			return nil
		case errors.Is(err, ErrHalt):
			w.log.Error("CRITICAL: watcher halted, operator action required", "err", err)
			return err
		case err != nil:
			// Transient (RPC or database): retry after the poll interval.
			w.log.Warn("tick failed, will retry", "err", err)
			caughtUp = true
		}
		if caughtUp {
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(w.cfg.PollInterval):
			}
		}
	}
}

// Tick processes at most one batch. caughtUp is true when the cursor has
// reached the head.
func (w *Watcher) Tick(ctx context.Context) (caughtUp bool, err error) {
	id := w.chain.ID()
	head, err := w.chain.Head(ctx)
	if err != nil {
		return false, err
	}
	cur, err := w.cursor(ctx, head)
	if err != nil {
		return false, err
	}

	base, reorged, err := w.findFork(ctx, cur)
	if err != nil {
		return false, err
	}
	if !reorged && cur.Block >= head.Number {
		return true, nil
	}
	if reorged {
		w.log.Warn("reorg detected", "chain", id, "fork_block", base.Block, "depth", cur.Block-base.Block)
	}

	// ---- read from the chain (no DB transaction open) ----
	from := base.Block + 1
	to := min(head.Number, base.Block+w.cfg.BatchSize)
	scan := from <= to
	windowStart := uint64(0)
	if head.Number+1 > w.cfg.ReorgWindow {
		windowStart = head.Number + 1 - w.cfg.ReorgWindow
	}

	headers := map[uint64]chain.BlockRef{}
	var transfers []chain.Transfer
	if scan {
		fromRef, err := w.chain.BlockAt(ctx, from)
		if err != nil {
			return false, err
		}
		if fromRef.ParentHash != base.Hash {
			// The chain changed since the reorg check; the next tick sees it.
			return false, nil
		}
		headers[from] = fromRef
		if transfers, err = w.chain.Transfers(ctx, from, to, w.contracts); err != nil {
			return false, err
		}
		need := []uint64{to}
		for n := max(from, windowStart); n <= to; n++ {
			need = append(need, n)
		}
		for _, t := range transfers {
			need = append(need, t.BlockNumber)
		}
		for _, n := range need {
			if _, ok := headers[n]; ok {
				continue
			}
			if headers[n], err = w.chain.BlockAt(ctx, n); err != nil {
				return false, err
			}
		}
		for _, t := range transfers {
			if headers[t.BlockNumber].Hash != t.BlockHash {
				return false, nil // a reorg happened between calls; retry
			}
		}
	}
	newCursor := base
	if scan {
		newCursor = store.Cursor{Block: to, Hash: headers[to].Hash}
	}

	// The confirmed tip: the newest block with enough confirmations that we
	// have also scanned. Expiry is judged on its timestamp (see
	// docs/state-machine.md). Capping it at the cursor matters while catching
	// up: a block we have not scanned yet could hold an on-time payment.
	var tip *chain.BlockRef
	if head.Number+1 >= w.cfg.Confirmations {
		tipNum := min(head.Number+1-w.cfg.Confirmations, newCursor.Block)
		ref, ok := headers[tipNum]
		if !ok {
			if ref, err = w.chain.BlockAt(ctx, tipNum); err != nil {
				return false, err
			}
		}
		tip = &ref
	}

	// ---- one atomic write ----
	err = w.st.Tx(ctx, func(q store.Q) error {
		affected := map[uuid.UUID]bool{}
		if reorged {
			n, err := q.CountConfirmedAbove(ctx, id, base.Block)
			if err != nil {
				return err
			}
			if n > 0 {
				return fmt.Errorf("%w: reorg at block %d removes %d confirmed transfers; raise CONFIRMATIONS", ErrHalt, base.Block, n)
			}
			orphaned, err := q.OrphanAbove(ctx, id, base.Block)
			if err != nil {
				return err
			}
			for _, inv := range orphaned {
				affected[inv] = true
			}
			if err := q.DeleteBlocksAbove(ctx, id, base.Block); err != nil {
				return err
			}
		}

		if err := w.recordTransfers(ctx, q, transfers, headers, affected); err != nil {
			return err
		}

		for n, h := range headers {
			if n >= windowStart || n == newCursor.Block {
				if err := q.SaveBlock(ctx, id, store.BlockRow{Number: n, Hash: h.Hash, ParentHash: h.ParentHash}); err != nil {
					return err
				}
			}
		}
		if err := q.PruneBlocksBelow(ctx, id, min(windowStart, newCursor.Block)); err != nil {
			return err
		}
		if err := q.SetCursor(ctx, id, newCursor); err != nil {
			return err
		}

		newlyConfirmed := map[uuid.UUID][]store.TransferRow{}
		tipTime := time.Time{}
		if tip != nil {
			tipTime = tip.Time
			confirmed, err := q.ConfirmUpTo(ctx, id, tip.Number)
			if err != nil {
				return err
			}
			merchants := map[uuid.UUID]uuid.UUID{}
			for _, t := range confirmed {
				m, ok := merchants[t.InvoiceID]
				if !ok {
					inv, err := q.Invoice(ctx, t.InvoiceID)
					if err != nil {
						return err
					}
					m, merchants[t.InvoiceID] = inv.MerchantID, inv.MerchantID
				}
				if _, err := ledger.PostTransfer(ctx, q, t, m); err != nil {
					return err
				}
				newlyConfirmed[t.InvoiceID] = append(newlyConfirmed[t.InvoiceID], t)
				affected[t.InvoiceID] = true
			}
			expiring, err := q.OpenInvoicesExpiredBy(ctx, tipTime)
			if err != nil {
				return err
			}
			for _, inv := range expiring {
				affected[inv] = true
			}
		}

		ids := make([]uuid.UUID, 0, len(affected))
		for inv := range affected {
			ids = append(ids, inv)
		}
		slices.SortFunc(ids, func(a, b uuid.UUID) int { return slices.Compare(a[:], b[:]) }) // stable lock order
		for _, inv := range ids {
			if err := w.evaluate(ctx, q, inv, tipTime, newlyConfirmed[inv]); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return false, err
	}
	return newCursor.Block >= head.Number, nil
}

// cursor returns the stored cursor, creating it on first start.
func (w *Watcher) cursor(ctx context.Context, head chain.BlockRef) (store.Cursor, error) {
	cur, err := w.st.Q().Cursor(ctx, w.chain.ID())
	if err == nil {
		return cur, nil
	}
	if !errors.Is(err, store.ErrNotFound) {
		return store.Cursor{}, err
	}
	start := uint64(max(w.cfg.StartBlock, 1))
	if w.cfg.StartBlock < 0 {
		start = max(head.Number, 1)
	}
	ref, err := w.chain.BlockAt(ctx, start-1)
	if err != nil {
		return store.Cursor{}, err
	}
	cur = store.Cursor{Block: ref.Number, Hash: ref.Hash}
	err = w.st.Tx(ctx, func(q store.Q) error {
		if err := q.SaveBlock(ctx, w.chain.ID(), store.BlockRow{Number: ref.Number, Hash: ref.Hash, ParentHash: ref.ParentHash}); err != nil {
			return err
		}
		return q.SetCursor(ctx, w.chain.ID(), cur)
	})
	w.log.Info("watcher starting fresh", "chain", w.chain.ID(), "first_block", start)
	return cur, err
}

// findFork returns the newest stored block that is still canonical. reorged
// is false when that is the cursor block itself.
func (w *Watcher) findFork(ctx context.Context, cur store.Cursor) (store.Cursor, bool, error) {
	stored, err := w.st.Q().RecentBlocks(ctx, w.chain.ID(), int(w.cfg.ReorgWindow))
	if err != nil {
		return store.Cursor{}, false, err
	}
	if len(stored) == 0 {
		stored = []store.BlockRow{{Number: cur.Block, Hash: cur.Hash}}
	}
	for i, b := range stored {
		ref, err := w.chain.BlockAt(ctx, b.Number)
		if errors.Is(err, chain.ErrBlockNotFound) {
			continue // the chain got shorter
		}
		if err != nil {
			return store.Cursor{}, false, err
		}
		if ref.Hash == b.Hash {
			return store.Cursor{Block: b.Number, Hash: b.Hash}, i > 0 || b.Number != cur.Block, nil
		}
	}
	return store.Cursor{}, false, fmt.Errorf("%w: no stored block within the last %d matches the chain", ErrHalt, len(stored))
}

func (w *Watcher) recordTransfers(ctx context.Context, q store.Q, transfers []chain.Transfer, headers map[uint64]chain.BlockRef, affected map[uuid.UUID]bool) error {
	if len(transfers) == 0 {
		return nil
	}
	var addrs []string
	for _, t := range transfers {
		addrs = append(addrs, t.To)
	}
	targets, err := q.DepositTargets(ctx, addrs)
	if err != nil {
		return err
	}
	for _, t := range transfers {
		inv, ok := targets[t.To]
		if !ok || t.Amount.IsZero() {
			continue // not ours, or a zero-value spam transfer
		}
		tok, ok := w.tokens[t.Token]
		if !ok {
			continue
		}
		inserted, err := q.InsertTransfer(ctx, store.TransferRow{
			Chain: w.chain.ID(), BlockNumber: t.BlockNumber, BlockHash: t.BlockHash,
			BlockTime: headers[t.BlockNumber].Time, TxHash: t.TxHash, LogIndex: t.LogIndex,
			TokenID: tok.ID, From: t.From, To: t.To, Amount: t.Amount, InvoiceID: inv,
		})
		if err != nil {
			return err
		}
		if inserted {
			w.log.Info("transfer seen", "invoice", inv, "token", tok.Symbol, "amount", t.Amount, "block", t.BlockNumber, "tx", t.TxHash)
		}
		affected[inv] = true
	}
	return nil
}

// evaluate re-derives one invoice's status from its transfers and writes
// the change and its events.
func (w *Watcher) evaluate(ctx context.Context, q store.Q, id uuid.UUID, tipTime time.Time, newlyConfirmed []store.TransferRow) error {
	inv, err := q.InvoiceForUpdate(ctx, id)
	if err != nil {
		return err
	}
	trs, err := q.LiveTransfers(ctx, id)
	if err != nil {
		return err
	}
	f := invoice.Facts{Amount: inv.Amount, ExpiresAt: inv.ExpiresAt, ConfirmedTipTime: tipTime}
	for _, t := range trs {
		if t.TokenID != inv.Token.ID {
			continue // wrong token: ledgered and reported, never counted as payment
		}
		f.Transfers = append(f.Transfers, invoice.Transfer{Amount: t.Amount, BlockTime: t.BlockTime, Confirmed: t.State == "confirmed"})
	}
	r, err := invoice.Next(inv.Status, f)
	if err != nil {
		return fmt.Errorf("%w: invoice %s: %w", ErrHalt, id, err)
	}

	prev := inv.Status
	if r.Status != prev || r.PaidOnTime.Cmp(inv.PaidOnTime) != 0 || r.PaidLate.Cmp(inv.PaidLate) != 0 {
		if err := q.UpdateInvoiceState(ctx, id, prev, r.Status, r.PaidOnTime, r.PaidLate); err != nil {
			return err
		}
		inv.Status, inv.PaidOnTime, inv.PaidLate = r.Status, r.PaidOnTime, r.PaidLate
	}
	now := w.now()
	if r.Status != prev {
		w.log.Info("invoice status", "invoice", id, "from", prev, "to", r.Status, "received", r.PaidOnTime.Add(r.PaidLate))
		ev, err := view.NewEvent(invoice.EventType(prev, r.Status), inv, string(prev), nil, now)
		if err != nil {
			return err
		}
		if err := q.InsertEvent(ctx, ev); err != nil {
			return err
		}
	}
	for _, t := range newlyConfirmed {
		// Funds that did not move the status: wrong token, or the invoice
		// was already terminal. They are in the ledger; tell the merchant.
		statusUnchangedTerminal := r.Status == prev && r.Status.Terminal()
		if t.TokenID == inv.Token.ID && !statusUnchangedTerminal {
			continue
		}
		ev, err := view.NewEvent(invoice.EventFundsReceived, inv, "", &view.Transfer{
			TxHash: t.TxHash, LogIndex: t.LogIndex, BlockNumber: t.BlockNumber, Token: t.TokenID, Amount: t.Amount,
		}, now)
		if err != nil {
			return err
		}
		if err := q.InsertEvent(ctx, ev); err != nil {
			return err
		}
	}
	return nil
}
