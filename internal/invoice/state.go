// Package invoice holds the payment state machine.
//
// The status of an invoice is never edited by hand. It is derived from facts
// (the invoice amount and expiry, the transfers seen on chain, and how far the
// chain is confirmed) by Evaluate, a pure function. The result is checked
// against an explicit table of allowed transitions before it is stored.
// Deriving status from facts is what makes restarts and reorgs simple: after
// either, the watcher just evaluates again. See docs/state-machine.md.
package invoice

import (
	"fmt"
	"time"

	"github.com/arifintahu/stablepay-demo/internal/money"
)

// Status is the payment state of an invoice.
type Status string

const (
	// Pending: created, no on-time transfer seen yet.
	Pending Status = "pending"
	// Detected: at least one on-time transfer seen, not enough confirmed yet.
	Detected Status = "detected"
	// Confirmed: exactly the amount arrived on time, with enough confirmations.
	Confirmed Status = "confirmed"
	// Overpaid: more than the amount arrived (confirmed).
	Overpaid Status = "overpaid"
	// Underpaid: expired with only part of the amount received on time.
	Underpaid Status = "underpaid"
	// Expired: expired with nothing received.
	Expired Status = "expired"
	// LatePaid: funds were confirmed in a block after the expiry.
	LatePaid Status = "late_paid"
)

// All lists every status, for validation and docs.
var All = []Status{Pending, Detected, Confirmed, Overpaid, Underpaid, Expired, LatePaid}

// allowed is the complete transition table. Several steps can happen in one
// watcher tick (for example when catching up after downtime), so a state may
// jump straight to any state that the facts can justify.
var allowed = map[Status][]Status{
	Pending:   {Detected, Confirmed, Overpaid, Underpaid, Expired, LatePaid},
	Detected:  {Pending, Confirmed, Overpaid, Underpaid, Expired, LatePaid},
	Confirmed: {Overpaid},
	Underpaid: {LatePaid},
	Expired:   {LatePaid},
	Overpaid:  {},
	LatePaid:  {},
}

// Valid reports whether s is a known status.
func (s Status) Valid() bool {
	_, ok := allowed[s]
	return ok
}

// Terminal reports whether no further transition can happen. Funds that still
// arrive later are recorded and reported, but the status stays.
func (s Status) Terminal() bool { return len(allowed[s]) == 0 }

// CanTransition reports whether from -> to is in the table.
// Staying in the same state is always allowed (it is not a transition).
func CanTransition(from, to Status) bool {
	if from == to {
		return from.Valid()
	}
	for _, s := range allowed[from] {
		if s == to {
			return true
		}
	}
	return false
}

// Transfer is one non-orphaned on-chain transfer into the invoice's address.
type Transfer struct {
	Amount    money.Amount
	BlockTime time.Time
	Confirmed bool
}

// Facts is everything Evaluate needs.
type Facts struct {
	Amount    money.Amount
	ExpiresAt time.Time
	// ConfirmedTipTime is the timestamp of the newest block that already has
	// the required confirmations. Expiry is judged on this chain time, not on
	// the wall clock, so watcher downtime never expires an invoice that was
	// paid in time, and a reorg (shallower than the confirmation depth) can
	// never undo an expiry decision.
	ConfirmedTipTime time.Time
	Transfers        []Transfer
}

// Result is the derived state.
type Result struct {
	Status     Status
	PaidOnTime money.Amount // confirmed, block time <= expiry
	PaidLate   money.Amount // confirmed, block time > expiry
	SeenOnTime money.Amount // on time, confirmed or not
}

// onTime: a transfer counts as on time when its block timestamp is at or
// before the expiry. Block time is the only clock both sides can verify.
func onTime(t Transfer, expiresAt time.Time) bool { return !t.BlockTime.After(expiresAt) }

// Evaluate derives the status that the facts justify, starting from current.
// It does not check the transition table; Next does.
func Evaluate(current Status, f Facts) Result {
	var r Result
	unconfirmedOnTime := false
	for _, t := range f.Transfers {
		switch {
		case onTime(t, f.ExpiresAt):
			r.SeenOnTime = r.SeenOnTime.Add(t.Amount)
			if t.Confirmed {
				r.PaidOnTime = r.PaidOnTime.Add(t.Amount)
			} else {
				unconfirmedOnTime = true
			}
		case t.Confirmed:
			r.PaidLate = r.PaidLate.Add(t.Amount)
		}
	}
	paid := r.PaidOnTime.Add(r.PaidLate)

	switch current {
	case Overpaid, LatePaid:
		r.Status = current // terminal
		return r
	case Confirmed:
		if paid.Cmp(f.Amount) > 0 {
			r.Status = Overpaid
		} else {
			r.Status = Confirmed
		}
		return r
	case Expired, Underpaid:
		if !r.PaidLate.IsZero() {
			r.Status = LatePaid
		} else {
			r.Status = current
		}
		return r
	}

	// current is Pending or Detected.
	if r.PaidOnTime.Cmp(f.Amount) >= 0 {
		if paid.Cmp(f.Amount) > 0 {
			r.Status = Overpaid
		} else {
			r.Status = Confirmed
		}
		return r
	}

	expired := f.ConfirmedTipTime.After(f.ExpiresAt)
	switch {
	case !expired && r.SeenOnTime.IsZero():
		r.Status = Pending
	case !expired, unconfirmedOnTime:
		// Not expired yet, or expired but an on-time transfer is still
		// waiting for confirmations: decide when it is final.
		r.Status = Detected
	case !r.PaidLate.IsZero():
		r.Status = LatePaid
	case !r.PaidOnTime.IsZero():
		r.Status = Underpaid
	default:
		r.Status = Expired
	}
	return r
}

// Next evaluates the facts and checks the result against the transition
// table. An error means the facts contradict the history (for example a
// reorg deeper than the confirmation depth); the caller must not store it.
func Next(current Status, f Facts) (Result, error) {
	r := Evaluate(current, f)
	if !CanTransition(current, r.Status) {
		return r, fmt.Errorf("invoice: transition %s -> %s is not allowed", current, r.Status)
	}
	return r, nil
}

// EventType is the webhook event name for entering status to from from.
func EventType(from, to Status) string {
	if from == Detected && to == Pending {
		return "invoice.reverted" // a reorg removed the transfers we had seen
	}
	return "invoice." + string(to)
}

// EventFundsReceived is sent when funds are confirmed for an invoice whose
// status does not change (it is already terminal). The funds are still in
// the ledger; the merchant decides whether to refund them.
const EventFundsReceived = "invoice.funds_received"
