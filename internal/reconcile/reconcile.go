// Package reconcile compares the ledger with the chain.
//
// For every deposit address and every token, the balance of its ledger
// asset account must equal the token balance the chain reports, at the same
// block. Any difference means tokens moved without us recording them (or we
// recorded something that did not happen) and must be investigated.
package reconcile

import (
	"context"
	"fmt"
	"io"
	"math/big"
	"strings"
	"text/tabwriter"

	"github.com/ArifinLabs/stablepay-demo/internal/chain"
	"github.com/ArifinLabs/stablepay-demo/internal/ledger"
	"github.com/ArifinLabs/stablepay-demo/internal/money"
	"github.com/ArifinLabs/stablepay-demo/internal/store"
)

type Row struct {
	Address string
	Token   store.Token
	Ledger  money.Amount
	OnChain money.Amount
	Diff    *big.Int // on chain minus ledger
}

type Report struct {
	Chain      string
	Block      uint64
	Rows       []Row
	Mismatches int
	Debits     money.Amount
	Credits    money.Amount
}

// OK reports whether every row matches and the ledger balances.
func (r Report) OK() bool { return r.Mismatches == 0 && r.Debits.Cmp(r.Credits) == 0 }

// Run reconciles at the newest block the watcher has fully confirmed:
// cursor + 1 - confirmations. Every transfer at or below it has been
// confirmed and posted, so the two sides are comparable.
func Run(ctx context.Context, c chain.Chain, q store.Q, tokens []store.Token, confirmations uint64) (Report, error) {
	cur, err := q.Cursor(ctx, c.ID())
	if err != nil {
		return Report{}, fmt.Errorf("reconcile: watcher cursor: %w", err)
	}
	if cur.Block+1 < confirmations {
		return Report{}, fmt.Errorf("reconcile: the watcher has not confirmed any block yet")
	}
	r := Report{Chain: c.ID(), Block: cur.Block + 1 - confirmations}

	addrs, err := q.AllDepositAddresses(ctx)
	if err != nil {
		return Report{}, err
	}
	for _, a := range addrs {
		for _, t := range tokens {
			l, err := q.AccountBalanceAt(ctx, ledger.DepositAccount(t.ID, a), r.Block)
			if err != nil {
				return Report{}, err
			}
			oc, err := c.BalanceAt(ctx, t.Contract, a, r.Block)
			if err != nil {
				return Report{}, err
			}
			row := Row{Address: a, Token: t, Ledger: l, OnChain: oc, Diff: new(big.Int).Sub(oc.Big(), l.Big())}
			if row.Diff.Sign() != 0 {
				r.Mismatches++
			}
			r.Rows = append(r.Rows, row)
		}
	}
	if r.Debits, r.Credits, err = q.TrialBalance(ctx); err != nil {
		return Report{}, err
	}
	return r, nil
}

// Write prints the report as a table. Rows where both sides are zero are
// summarised, not listed.
func (r Report) Write(out io.Writer) error {
	w := &strings.Builder{}
	fmt.Fprintf(w, "Reconciliation on %s at block %d\n\n", r.Chain, r.Block)
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', tabwriter.AlignRight)
	fmt.Fprintln(tw, "ADDRESS\tTOKEN\tLEDGER\tON CHAIN\tDIFF\t")
	empty := 0
	for _, row := range r.Rows {
		if row.Ledger.IsZero() && row.OnChain.IsZero() {
			empty++
			continue
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t\n", row.Address, row.Token.Symbol,
			row.Ledger.Format(row.Token.Decimals), row.OnChain.Format(row.Token.Decimals), row.Diff)
	}
	_ = tw.Flush() // writes to a strings.Builder cannot fail
	fmt.Fprintf(w, "\n%d address/token pairs checked (%d empty on both sides), %d mismatched\n", len(r.Rows), empty, r.Mismatches)
	fmt.Fprintf(w, "Ledger trial balance: debits %s, credits %s\n", r.Debits, r.Credits)
	if r.OK() {
		fmt.Fprintln(w, "RESULT: OK, difference 0")
	} else {
		fmt.Fprintln(w, "RESULT: MISMATCH, investigate before paying out")
	}
	_, err := io.WriteString(out, w.String())
	return err
}
