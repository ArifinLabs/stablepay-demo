# Accept USDT and USDC in your app, safely

*stablepay-demo: a reference implementation of stablecoin payments. Go,
PostgreSQL, go-ethereum.*

## The problem

Taking a stablecoin payment looks like "show an address, wait for a
transfer". In production, the hard part is everything around that:

- **Which payment belongs to which order?** A shared address cannot tell you.
- **When is a payment final?** A transfer you saw can disappear in a chain
  reorg. If you ship on the first sighting, you can ship for free.
- **What if the service restarts, or misses blocks?** Missed transfers mean
  angry customers. Double-counted ones mean lost money.
- **What if the customer pays too little, too much, too late, or in the wrong
  token?**
- **Can you prove the books match the chain?** Finance and auditors will ask.

## How it works

```mermaid
flowchart LR
    A[Your backend<br/>creates invoice] --> B[Unique deposit<br/>address from xpub]
    B --> C[Customer pays<br/>USDT / USDC]
    C --> D[Watcher sees transfer<br/>status: detected]
    D --> E[12 confirmations,<br/>reorg-checked<br/>status: confirmed]
    E --> F[Ledger entry<br/>Dr deposit / Cr merchant]
    E --> G[Signed webhook<br/>to your backend]
    F --> H[Reconciliation<br/>ledger = chain, diff 0]
```

## Guarantees

| | |
|---|---|
| **No keys on the server** | The service holds only an xpub. It derives a fresh address per invoice and can sign nothing. |
| **One address per invoice, never reused** | Every payment maps to exactly one order, even a late one. |
| **Final means final** | Paid only after N confirmations (default 12). Shallow reorgs are rolled back automatically. A deeper reorg halts the watcher for a human. |
| **Nothing lost on restart** | Every block batch commits atomically with its cursor. Replays are idempotent. |
| **Every edge case has a state** | pending, detected, confirmed, overpaid, underpaid, expired, late_paid. Each transition is documented and tested. |
| **Integer money** | Minor units end to end (`"25000000"` = 25 USDT). No floats in the API, the code or the database. |
| **Webhooks you can trust** | HMAC-SHA256 with a timestamp (replay protection), an event ID (dedupe), retries with backoff, and a transactional outbox (no lost or phantom events). |
| **Books that balance** | Double-entry, append-only ledger. The database rejects unbalanced journals. Reconciliation against on-chain balances prints difference 0. |

## What a client gets

- **A working integration**, not a slide: invoice API, deposit addresses,
  chain watcher, webhooks, ledger and reconciliation, adapted to your stack and
  your chains (Ethereum, L2s, other EVM chains; Tron on request).
- **Tests that prove it**: unit tests for every state transition and the
  signature scheme, Postgres-backed tests for reorgs and restarts, and an
  end-to-end test on a local chain in CI.
- **A runnable demo**: `make demo` runs one full payment locally in about a
  minute.
- **Documentation**: architecture, the state machine, security notes, a
  production checklist (HSM/KMS, sweeping, monitoring) and a webhook receiver
  your team can copy.
- **A clear path to production**: key custody with KMS/HSM or an MPC provider,
  sweeping to treasury, monitoring and alerting, RPC redundancy, refunds.

*Testnet reference code. MIT licensed. No real funds, no custody.*
