// Package chain is the boundary between the payment logic and a blockchain.
//
// Everything above this package (watcher, ledger, reconciliation) talks to
// this interface only. Addresses and hashes are opaque strings in the chain's
// own canonical form, so a non-EVM chain (Tron, say) can be added by writing
// one more implementation, without touching the payment logic.
package chain

import (
	"context"
	"errors"
	"time"

	"github.com/ArifinLabs/stablepay-demo/internal/money"
)

// ErrBlockNotFound: the chain has no block at that height (yet, or any more
// after a reorg to a shorter chain).
var ErrBlockNotFound = errors.New("chain: block not found")

// BlockRef identifies a block.
type BlockRef struct {
	Number     uint64
	Hash       string
	ParentHash string
	Time       time.Time
}

// Transfer is one token transfer log.
type Transfer struct {
	BlockNumber uint64
	BlockHash   string
	TxHash      string
	LogIndex    uint
	Token       string // token contract
	From        string
	To          string
	Amount      money.Amount
}

// Chain reads what the watcher and reconciler need from one chain.
type Chain interface {
	// ID is a stable name, e.g. "evm:11155111".
	ID() string
	// Head returns the newest block.
	Head(ctx context.Context) (BlockRef, error)
	// BlockAt returns the canonical block at height n.
	BlockAt(ctx context.Context, n uint64) (BlockRef, error)
	// Transfers returns transfers of the given tokens in blocks [from, to].
	Transfers(ctx context.Context, from, to uint64, tokens []string) ([]Transfer, error)
	// BalanceAt returns holder's token balance as of block.
	BalanceAt(ctx context.Context, token, holder string, block uint64) (money.Amount, error)
	// CanonicalAddress validates an address and returns its canonical form.
	CanonicalAddress(addr string) (string, error)
}
