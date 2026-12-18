package invoice

import (
	"testing"
	"time"

	"github.com/arifintahu/stablepay-demo/internal/money"
)

var (
	expiry = time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	before = expiry.Add(-time.Minute)
	after  = expiry.Add(time.Minute)
	amt    = money.MustParse("10000000") // 10.000000 USDC
)

func tr(amount string, at time.Time, confirmed bool) Transfer {
	return Transfer{Amount: money.MustParse(amount), BlockTime: at, Confirmed: confirmed}
}

func facts(tip time.Time, ts ...Transfer) Facts {
	return Facts{Amount: amt, ExpiresAt: expiry, ConfirmedTipTime: tip, Transfers: ts}
}

func TestEvaluate(t *testing.T) {
	tests := []struct {
		name    string
		current Status
		facts   Facts
		want    Status
	}{
		{"nothing seen, before expiry", Pending, facts(before), Pending},
		{"unconfirmed full payment", Pending, facts(before, tr("10000000", before, false)), Detected},
		{"confirmed exact payment", Detected, facts(before, tr("10000000", before, true)), Confirmed},
		{"confirmed in one tick from pending", Pending, facts(before, tr("10000000", before, true)), Confirmed},
		{"two parts add up", Detected, facts(before, tr("4000000", before, true), tr("6000000", before, true)), Confirmed},
		{"partial confirmed, not expired", Detected, facts(before, tr("4000000", before, true)), Detected},
		{"overpaid on time", Detected, facts(before, tr("10000001", before, true)), Overpaid},
		{"confirmed then extra funds", Confirmed, facts(after, tr("10000000", before, true), tr("1", after, true)), Overpaid},
		{"confirmed stays with unconfirmed extra", Confirmed, facts(before, tr("10000000", before, true), tr("1", before, false)), Confirmed},
		{"expired, nothing", Pending, facts(after), Expired},
		{"expiry passed on wall clock but not on confirmed chain", Pending, facts(before), Pending},
		{"expired, partial on time", Detected, facts(after, tr("4000000", before, true)), Underpaid},
		{"expired but on-time transfer still confirming", Detected, facts(after, tr("10000000", before, false)), Detected},
		{"paid in full on time, confirmed after expiry", Detected, facts(after, tr("10000000", before, true)), Confirmed},
		{"late payment", Expired, facts(after, tr("10000000", after, true)), LatePaid},
		{"late payment in one tick from pending", Pending, facts(after, tr("10000000", after, true)), LatePaid},
		{"underpaid then late top-up", Underpaid, facts(after, tr("4000000", before, true), tr("6000000", after, true)), LatePaid},
		{"partial on time plus late completes, in one tick", Detected, facts(after, tr("4000000", before, true), tr("6000000", after, true)), LatePaid},
		{"late transfer not yet confirmed", Expired, facts(after, tr("10000000", after, false)), Expired},
		{"late transfer seen before expiry is final", Pending, facts(before, tr("10000000", after, false)), Pending},
		{"reorg removed the only transfer", Detected, facts(before), Pending},
		{"reorg removed the transfer, then expired", Detected, facts(after), Expired},
		{"overpaid is terminal", Overpaid, facts(after, tr("99", after, true)), Overpaid},
		{"late_paid is terminal", LatePaid, facts(after, tr("99", after, true)), LatePaid},
		{"block exactly at expiry counts as on time", Detected, facts(after, tr("10000000", expiry, true)), Confirmed},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := Next(tt.current, tt.facts)
			if err != nil {
				t.Fatalf("Next: %v", err)
			}
			if got.Status != tt.want {
				t.Fatalf("status = %s, want %s", got.Status, tt.want)
			}
		})
	}
}

func TestEvaluateTotals(t *testing.T) {
	r := Evaluate(Detected, facts(after,
		tr("4000000", before, true),
		tr("1000000", before, false),
		tr("6000000", after, true),
		tr("500", after, false), // late and unconfirmed: counted nowhere yet
	))
	if r.PaidOnTime.String() != "4000000" || r.PaidLate.String() != "6000000" || r.SeenOnTime.String() != "5000000" {
		t.Fatalf("totals = on time %s, late %s, seen %s", r.PaidOnTime, r.PaidLate, r.SeenOnTime)
	}
}

func TestTransitionTable(t *testing.T) {
	forbidden := [][2]Status{
		{Confirmed, Pending}, {Confirmed, Detected}, {Confirmed, Expired}, {Confirmed, LatePaid},
		{Expired, Detected}, {Expired, Pending}, {Expired, Confirmed},
		{Underpaid, Confirmed}, {Underpaid, Expired},
		{Overpaid, Confirmed}, {LatePaid, Confirmed}, {LatePaid, Expired},
		{Pending, "bogus"}, {"bogus", Pending},
	}
	for _, p := range forbidden {
		if CanTransition(p[0], p[1]) {
			t.Errorf("%s -> %s allowed, want forbidden", p[0], p[1])
		}
	}
	for _, s := range All {
		if !CanTransition(s, s) {
			t.Errorf("staying in %s must be allowed", s)
		}
	}
	for _, s := range []Status{Overpaid, LatePaid} {
		if !s.Terminal() {
			t.Errorf("%s must be terminal", s)
		}
	}
}

// Whatever the facts, Evaluate must never propose a transition outside the
// table. This sweeps every status against a grid of fact combinations.
func TestEvaluateNeverLeavesTable(t *testing.T) {
	amounts := []string{"4000000", "10000000", "10000001"}
	times := []time.Time{before, expiry, after}
	var grid []Facts
	for _, tip := range times {
		grid = append(grid, facts(tip))
		for _, a := range amounts {
			for _, bt := range times {
				for _, c := range []bool{false, true} {
					grid = append(grid, facts(tip, tr(a, bt, c)))
					grid = append(grid, facts(tip, tr(a, bt, c), tr("6000000", after, true)))
				}
			}
		}
	}
	for _, s := range All {
		for _, f := range grid {
			// A confirmed transfer's block can't be newer than the confirmed tip.
			if !consistent(f) {
				continue
			}
			if r := Evaluate(s, f); !CanTransition(s, r.Status) {
				t.Fatalf("from %s with %+v: proposed %s", s, f, r.Status)
			}
		}
	}
}

func consistent(f Facts) bool {
	for _, t := range f.Transfers {
		if t.Confirmed && t.BlockTime.After(f.ConfirmedTipTime) {
			return false
		}
	}
	return true
}

func TestEventType(t *testing.T) {
	if got := EventType(Detected, Pending); got != "invoice.reverted" {
		t.Errorf("reorg event = %s", got)
	}
	if got := EventType(Detected, Confirmed); got != "invoice.confirmed" {
		t.Errorf("confirm event = %s", got)
	}
}
