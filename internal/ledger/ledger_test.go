package ledger

import (
	"testing"

	"github.com/google/uuid"

	"github.com/arifintahu/stablepay-demo/internal/money"
	"github.com/arifintahu/stablepay-demo/internal/store"
)

func TestEntriesBalance(t *testing.T) {
	tr := store.TransferRow{TokenID: "evm:1:USDC", To: "0xabc", Amount: money.MustParse("2500000"), State: "confirmed"}
	es := Entries(tr, uuid.New())
	var d, c money.Amount
	for _, e := range es {
		switch e.Direction {
		case 'D':
			d = d.Add(e.Amount)
		case 'C':
			c = c.Add(e.Amount)
		default:
			t.Fatalf("bad direction %q", e.Direction)
		}
	}
	if d.Cmp(c) != 0 || d.String() != "2500000" {
		t.Fatalf("debits %s, credits %s", d, c)
	}
	if es[0].AccountCode != "asset:deposit:evm:1:USDC:0xabc" {
		t.Fatalf("deposit account = %s", es[0].AccountCode)
	}
}

func TestOnlyConfirmedTransfersPost(t *testing.T) {
	_, err := PostTransfer(t.Context(), store.Q{}, store.TransferRow{State: "seen"}, uuid.New())
	if err == nil {
		t.Fatal("unconfirmed transfer posted")
	}
}
