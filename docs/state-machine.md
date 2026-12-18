# Invoice state machine

An invoice's status is **derived, never edited**. On every watcher tick,
`invoice.Evaluate` (in [`internal/invoice/state.go`](../internal/invoice/state.go))
computes the status from facts:

- the invoice amount and `expires_at`
- the transfers into its deposit address that are still on the canonical chain
- for each transfer, whether it has the required confirmations
- the **confirmed tip time**: the timestamp of the newest block that already has
  the required confirmations

The proposed status is then checked against the transition table
(`invoice.CanTransition`) before it is stored. A transition outside the table is
refused and logged as an incident; it can only happen if the chain contradicts
history we already treated as final (a reorg deeper than the confirmation depth).

## Two rules that decide everything

1. **On time means block time.** A transfer is on time when the timestamp of the
   block that includes it is at or before `expires_at`. Both the payer and the
   merchant can verify a block timestamp; neither can verify our server clock.
2. **Expiry is judged on confirmed chain time.** An invoice expires when the
   confirmed tip time passes `expires_at`, not when the wall clock does. So:
   - if the watcher is down for an hour, an invoice paid on time is not marked
     expired when it comes back;
   - a reorg shallower than the confirmation depth cannot undo an expiry
     decision, because the decision was made on blocks that are already final.

## Diagram

```mermaid
stateDiagram-v2
    [*] --> pending
    pending --> detected: on-time transfer seen (0 conf)
    detected --> pending: reorg removed it
    pending --> confirmed: on-time confirmed total = amount
    detected --> confirmed: on-time confirmed total = amount
    pending --> overpaid: confirmed total > amount
    detected --> overpaid: confirmed total > amount
    confirmed --> overpaid: extra funds confirmed
    detected --> underpaid: expired, 0 < on-time confirmed < amount
    pending --> expired: expired, nothing received
    detected --> expired: expired, the seen transfer was reorged out
    expired --> late_paid: funds confirmed in a block after expiry
    underpaid --> late_paid: funds confirmed in a block after expiry
    pending --> late_paid: (catch-up) only late funds
    detected --> late_paid: (catch-up) partial + late funds
    pending --> underpaid: (catch-up)
    overpaid --> [*]
    late_paid --> [*]
    confirmed --> [*]
```

## Transitions

| From | To | When | Webhook event |
|---|---|---|---|
| pending | detected | an on-time transfer is seen in a block, before it has confirmations | `invoice.detected` |
| detected | pending | a reorg removed every on-time transfer we had seen | `invoice.reverted` |
| pending, detected | confirmed | confirmed on-time total equals the amount | `invoice.confirmed` |
| pending, detected, confirmed | overpaid | confirmed total (on time + late) is above the amount | `invoice.overpaid` |
| pending, detected | underpaid | expired, and the confirmed on-time total is above 0 but below the amount | `invoice.underpaid` |
| pending, detected | expired | expired, and nothing on time was received | `invoice.expired` |
| pending, detected, expired, underpaid | late_paid | funds were confirmed in a block after the expiry | `invoice.late_paid` |

`pending` can jump straight to `confirmed`, `underpaid` or `late_paid` (and
`detected` to `late_paid`) when the watcher processes several blocks in one
tick, for example while catching up after downtime. The events then skip the
intermediate states; receivers should act on the state they are told, not on
the order of events.

### While expiry is reached but an on-time transfer is still confirming

The invoice stays `detected`. The decision (confirmed, overpaid or underpaid)
waits until that transfer is final. A payer who paid on time is never told
"underpaid" because the chain was slow to confirm.

## Terminal states

`overpaid` and `late_paid` are terminal. `confirmed` is terminal except for
`confirmed -> overpaid`. `expired` and `underpaid` can only move to `late_paid`.

Funds that arrive at an invoice already in a terminal state are still recorded
and posted to the ledger (they are real tokens at our address, and
reconciliation must account for them). The merchant gets an
`invoice.funds_received` event and decides whether to refund.

## What each state means for a merchant

| Status | Ship the order? | Money at the deposit address |
|---|---|---|
| pending | no | none yet |
| detected | no, show "payment seen, confirming" | maybe; can still be reorged out |
| confirmed | **yes** | exactly the amount, final |
| overpaid | **yes**, and refund the excess | more than the amount, final |
| underpaid | no; refund or ask for the rest | part of the amount, final |
| expired | no | none |
| late_paid | your call: accept, or refund | funds arrived after expiry, final |

## Reorgs deeper than the confirmation depth

They are not handled automatically. A `confirmed` invoice is never moved
back, because the merchant may already have shipped. The watcher stops and
logs a critical error so an operator can investigate. Pick the confirmation
depth so that this does not happen on the chain you use.
