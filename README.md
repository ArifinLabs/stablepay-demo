# stablepay-demo

A reference service that shows how an app can accept **USDT and USDC payments
safely**: one deposit address per invoice, confirmation tracking, reorg
handling, signed webhooks, a double-entry ledger and reconciliation against the
chain. Written in Go with PostgreSQL and go-ethereum. It runs end to end on a
local Anvil devnet with one command, and on Ethereum Sepolia.

For a one-page summary, see [docs/ONE-PAGER.md](docs/ONE-PAGER.md)
([PDF](docs/ONE-PAGER.pdf)).

> Testnet and devnet only. This repository holds no real keys and moves no
> real funds. It is a sample, not a custody product.

## 60-second overview

1. Your backend calls `POST /v1/invoices` with an amount in **integer minor
   units** (`"25000000"` = 25 USDT) and gets back a **fresh deposit address**,
   derived from an HD wallet xpub. The service never holds a private key.
2. The customer pays from any wallet, using the checkout page (address, amount,
   QR code, live status) or your own UI.
3. A **watcher** follows ERC-20 `Transfer` logs into deposit addresses. It
   marks the invoice `detected` at once and `confirmed` after 12 blocks
   (configurable). If a block is **reorged** out first, it rolls the invoice back.
4. Every status change is written in the same database transaction as an
   **outbox event**. That event is delivered to your webhook URL with an
   **HMAC-SHA256 signature, a timestamp and an event ID**, and retried with
   exponential backoff.
5. Every confirmed transfer is posted to a **double-entry ledger** (integers
   only, append-only, enforced balanced by the database).
   `stablepay reconcile` proves that the ledger equals on-chain balances:
   **difference 0**.

```
$ make demo
==> Creating an invoice for 25000000 USDT minor units
invoice:  08e4e067-4366-417a-a0f0-134e1f0da093
address:  0x9858EfFD232B4033E47d90003D41EC34EcaEda94
checkout: http://localhost:8080/pay/08e4e067-…   <- open this in a browser
==> Customer pays from a test wallet
==> Waiting for confirmations (12 blocks at 2s each)
20:19:41 status: detected
20:20:04 status: confirmed
==> Webhooks the merchant received (signature verified by the receiver)
event 7a204a1d-… invoice.detected: invoice 08e4e067-… is detected (amount 25000000, received 0)
event c9f452db-… invoice.confirmed: invoice 08e4e067-… is confirmed (amount 25000000, received 25000000)
-> fulfil order for invoice 08e4e067-…
==> Reconciling the ledger with on-chain balances
                                     ADDRESS  TOKEN     LEDGER   ON CHAIN  DIFF
  0x9858EfFD232B4033E47d90003D41EC34EcaEda94   USDT  25.000000  25.000000     0
Ledger trial balance: debits 25000000, credits 25000000
RESULT: OK, difference 0
```

## Architecture

```mermaid
flowchart LR
    subgraph Merchant
        BE[Merchant backend]
        WH[Webhook endpoint]
    end
    Payer([Customer wallet])

    subgraph stablepay-demo
        API[API<br/>invoices, checkout, QR]
        W[Watcher<br/>logs, confirmations, reorgs]
        D[Webhook dispatcher<br/>sign, retry, backoff]
        R[reconcile]
        DB[(PostgreSQL<br/>invoices, transfers, ledger,<br/>events outbox, cursor)]
    end

    Chain[(EVM chain<br/>Anvil or Sepolia)]

    BE -- "POST /v1/invoices" --> API
    API -- "derive address from xpub" --> DB
    Payer -- "ERC-20 transfer" --> Chain
    W -- "eth_getLogs, headers" --> Chain
    W -- "one transaction per batch" --> DB
    D -- "claim due events" --> DB
    D -- "signed POST" --> WH
    R -- "balanceOf at block N" --> Chain
    R -- "ledger balance at block N" --> DB
```

| Package | Responsibility |
|---|---|
| `internal/money` | Amounts as `big.Int` minor units. JSON strings in, JSON strings out, `NUMERIC(78,0)` in Postgres. No floats anywhere. |
| `internal/invoice` | The state machine: a pure function from facts to status, plus a transition table. [docs/state-machine.md](docs/state-machine.md) |
| `internal/hdwallet` | BIP-32/44 deposit addresses from a **watch-only xpub**. Refuses an xprv. |
| `internal/chain` | The chain interface. `internal/chain/evm` implements it with go-ethereum. Another EVM chain is config only; Tron would be one more implementation. |
| `internal/watcher` | Cursor, reorg detection, confirmations, expiry, all applied atomically. |
| `internal/ledger` | Posting rules: Dr deposit address, Cr merchant liability. |
| `internal/webhook` | Signing and verification, outbox dispatcher with backoff. |
| `internal/reconcile` | Ledger vs `balanceOf`, per address and token, at one block. |
| `internal/api`, `web/` | REST API and the checkout page. |
| `examples/webhook-receiver` | A dependency-free receiver that verifies signatures and dedupes. |
| `contracts/` | Foundry: `MockStablecoin` (6 decimals) and its deploy script. |

## Payment states

`pending → detected → confirmed`, plus `overpaid`, `underpaid`, `expired` and
`late_paid`. Every transition, and why it happens, is in
**[docs/state-machine.md](docs/state-machine.md)**. Two rules drive all of them:

- A payment is **on time** if the block that includes it has a timestamp at or
  before the expiry. Our server clock does not decide it.
- An invoice **expires** when the newest *confirmed* block passes the expiry.
  So watcher downtime never expires a paid invoice, and a shallow reorg never
  undoes an expiry.

## Run locally

Needs Docker (Compose v2). For tests: Go (the toolchain in `go.mod` downloads
automatically) and Foundry.

```sh
git clone --recurse-submodules <this repo> && cd stablepay-demo
make demo          # or, without make (Windows Git Bash): bash scripts/demo.sh
```

`make demo` starts Postgres, Anvil (a block every 2 s), deploys the mock
tokens, starts the API and the watcher, then runs one full payment: create a
merchant, start the example webhook receiver, create an invoice, pay it from a
test wallet, wait for 12 confirmations, show the verified webhooks and run
reconciliation. Open the printed checkout URL to watch the status change live.
Set `PAUSE=30` to get time to open the page before the payment is sent. If
port 8080 is taken (on Windows, IIS or another system service often holds it),
run `API_PORT=18080 make demo`.

```sh
make up            # just the stack: http://localhost:8080
make down          # stop and delete everything
make test          # unit tests (database tests skip without Postgres)
make test-db       # unit tests incl. Postgres (starts a throwaway container)
make test-integration   # end to end against a local Anvil node
make contracts     # forge build + forge test
make lint          # golangci-lint in Docker
```

### API in four calls

```sh
# 1. Create a merchant (admin). The API key and webhook secret are shown once.
curl -s -X POST localhost:8080/v1/merchants -H "Authorization: Bearer local-demo-admin-token" \
  -d '{"name":"Acme","webhook_url":"https://acme.example/webhooks/stablepay"}'

# 2. Create an invoice. Amount is a string of minor units. Idempotency-Key makes retries safe.
curl -s -X POST localhost:8080/v1/invoices -H "Authorization: Bearer $API_KEY" \
  -H "Idempotency-Key: order-1042" \
  -d '{"amount":"25000000","token":"USDT","expires_in_seconds":1800}'

# 3. Read its status (or wait for the webhook).
curl -s localhost:8080/v1/invoices/$ID -H "Authorization: Bearer $API_KEY"

# 4. Change the webhook URL (returns a new secret).
curl -s -X PUT localhost:8080/v1/webhook -H "Authorization: Bearer $API_KEY" -d '{"url":"https://acme.example/hook"}'
```

The customer-facing page is `GET /pay/{id}`, with `GET /pay/{id}/status` and
`GET /pay/{id}/qr.png` (an [EIP-681](https://eips.ethereum.org/EIPS/eip-681)
payment request that wallets can scan).

### Verifying a webhook (any language)

```
StablePay-Event-Id:   9a42…            same on every retry: store it and skip duplicates
StablePay-Event-Type: invoice.confirmed
StablePay-Signature:  t=1767225600,v1=<hex HMAC-SHA256(secret, "1767225600." + raw body)>
```

Reject the request if `t` is more than 5 minutes from your clock or no `v1`
matches (compare in constant time). Answer 2xx quickly. See
[examples/webhook-receiver/main.go](examples/webhook-receiver/main.go).

## Run on Sepolia

1. Get Sepolia ETH from a faucet, and testnet USDC from Circle's faucet
   (Circle's Sepolia USDC is `0x1c7D4B196Cb0C7B01d743Fbc6116a902379C7238`).
2. Deploy the mock USDT (USDC already exists there):
   ```sh
   cd contracts
   DEPLOY_USDC=false forge script script/DeployMocks.s.sol \
     --rpc-url $SEPOLIA_RPC_URL --broadcast --private-key $DEPLOYER_PRIVATE_KEY
   ```
   Use a throwaway key that holds only test ETH.
3. Make your own test wallet and give the service only its xpub:
   ```sh
   HD_MNEMONIC="<a fresh test mnemonic>" go run ./cmd/stablepay keys xpub
   ```
4. `cp .env.example .env` and set `RPC_URL`, `HD_XPUB`, `ADMIN_TOKEN`, a
   `DATABASE_URL`, and
   `TOKENS=USDC:0x1c7D4B196Cb0C7B01d743Fbc6116a902379C7238,USDT:<your MockStablecoin>`.
   Keep `START_BLOCK=-1` so the watcher starts at the current head.
5. Run `stablepay api` and `stablepay watcher` with that environment (for
   example `set -a; . ./.env; set +a; go run ./cmd/stablepay watcher`). Create
   an invoice and pay it from MetaMask. Sepolia confirmations take about
   12 × 12 s.
6. `go run ./cmd/stablepay reconcile` should print `difference 0`.

## Security notes

**Key handling**
- The service loads only an account-level **xpub**. It can derive every deposit
  address and sign nothing. Startup fails if it is given an xprv or an xpub at
  the wrong depth.
- The seed lives elsewhere (offline here; an HSM/KMS in production, used only by
  a separate sweeping service). A leaked database or API server exposes no keys.
- Secrets come only from the environment. The repository holds only public test
  values: the BIP-39 "abandon … about" xpub and Anvil's dev keys.
- Merchant API keys are stored as SHA-256 hashes and shown once. The admin token
  is compared in constant time.
- Each invoice gets an HD index from a database sequence and **an address is
  never reused**. A late payment to an old address can never be credited to a
  new invoice.

**Confirmations**
- An invoice is `detected` at 0 confirmations (good for UX) but only
  `confirmed`, ledgered and webhooked as paid after `CONFIRMATIONS` blocks
  (default 12).
- Token decimals are read from the contract at startup, so configuration cannot
  disagree with the chain about what "1 USDT" is.

**Reorgs**
- The watcher keeps the hashes of the last `REORG_WINDOW` blocks. Each tick it
  walks back to the newest stored block that is still canonical, orphans the
  unconfirmed transfers above it and rescans. Affected invoices go
  `detected → pending` (`invoice.reverted` webhook).
- Transfers are keyed by `(block hash, log index)`, so a transaction that
  reappears in a different block is a new record. The orphaned one stays for
  audit.
- If a reorg would remove a **confirmed** transfer (deeper than the
  confirmation depth), the watcher **halts** and logs a critical error. It does
  not silently un-confirm a payment a merchant may already have shipped.
- Tested with a fake chain (unit tests) and with real Anvil snapshots
  (`evm_snapshot` / `evm_revert`, integration test).

**Restarts and idempotency**
- The last processed block is stored. Each batch (orphaning, transfers,
  confirmations, ledger postings, status changes, events, cursor) commits in
  **one transaction**. A crash replays the batch, and every write is idempotent
  (unique keys plus `ON CONFLICT DO NOTHING`, one ledger journal per transfer).
- A Postgres advisory lock lets only one watcher per chain run.
- `POST /v1/invoices` honours `Idempotency-Key`. The same key with a different
  amount or token is a `409`.
- Webhooks use a transactional outbox: an event exists only if its status
  change committed, and it is retried until delivered. Receivers dedupe on the
  event ID.

**Amounts and the ledger**
- Amounts are integer strings in the API (a JSON number is rejected, because
  many clients parse it as a float), `big.Int` in Go and `NUMERIC(78,0)` in
  SQL.
- The ledger is append-only (triggers reject `UPDATE` and `DELETE`). A deferred
  constraint trigger rejects any transaction whose journal does not balance.
- Wrong-token, underpaid and late funds are ledgered too: they really are at
  our address. The invoice status tells the merchant what to do with them.

**Webhooks**
- HMAC-SHA256 over `timestamp.body`, a 5-minute replay window, several `v1`
  values allowed for secret rotation, and redirects never followed.

## What I'd add for production

- **HSM/KMS for keys.** Keep the seed in AWS KMS / GCP KMS / an HSM or MPC
  provider, and derive the xpub from it. Signing happens only in a separate,
  locked-down sweeper.
- **Sweeping.** Move funds from deposit addresses to a treasury wallet, with
  gas top-ups (or ERC-4337 / permit-based flows), batching, and ledger entries
  for every sweep and fee.
- **Monitoring and alerting.** Metrics for watcher lag (head minus cursor), RPC
  errors, webhook failure rate, open invoices and reconciliation diffs. Page on
  a watcher halt or any non-zero reconciliation diff.
- **RPC redundancy.** Two or more providers, with head-agreement checks before
  trusting logs.
- **Chain-specific finality.** Use the `finalized` block tag where the chain
  offers it, instead of a fixed depth.
- **Refunds and suspense handling.** A workflow for overpaid, underpaid, late
  and wrong-token funds, with its own ledger accounts.
- **Secrets at rest.** Encrypt webhook secrets with a KMS data key. Allow
  overlapping secrets during rotation.
- **SSRF protection** for merchant webhook URLs (block private address ranges).
  The demo allows them so it can call a container.
- **Token quirks.** Real USDT is pausable and can blacklist addresses. Watch for
  those events and handle a frozen deposit address.
- **Multi-tenant hardening.** Per-merchant rate limits, audit logs and key
  rotation.
- **More chains.** Another EVM chain (Polygon, Arbitrum, Base) is configuration
  only. Tron is one more `chain.Chain` implementation (TRC-20 logs, base58
  addresses).

## Testing

| Layer | What it covers |
|---|---|
| Unit (`go test ./...`) | money parsing and bounds; every state transition, plus a sweep proving `Evaluate` never leaves the transition table; webhook signing, including a vector computed with `openssl`; HD derivation against public vectors; config |
| Postgres (`make test-db`) | schema constraints; ledger balance and append-only triggers; idempotent invoice creation; delivery leasing; the watcher against a fake chain (reorgs, deep-reorg halt, restart replay, catch-up, expiry, late, underpaid, overpaid, wrong token); the dispatcher against an HTTP server; the API |
| Integration (`make test-integration`) | real Anvil, real contracts: pay → confirm → signed webhooks → a reorg via `evm_revert` → wrong token → watcher restart → reconcile = 0 |
| Contracts (`forge test`) | the mock token's decimals, Transfer event and mint |

CI (GitHub Actions) runs lint, gofmt, all of the above and a Docker build.

## License

MIT. See [LICENSE](LICENSE).
