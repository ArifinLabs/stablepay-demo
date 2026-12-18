#!/usr/bin/env bash
# One full payment, end to end, on a local Anvil devnet:
#   start the stack -> create a merchant -> start a webhook receiver ->
#   create an invoice -> pay it from a test wallet -> watch it confirm ->
#   show the signed webhooks -> reconcile the ledger with the chain.
#
# Needs: docker (compose v2), curl. Works in Git Bash, WSL, macOS and Linux.
set -euo pipefail
cd "$(dirname "$0")/.."

API="http://localhost:${API_PORT:-8080}" # set API_PORT if 8080 is taken
ADMIN_TOKEN="${ADMIN_TOKEN:-local-demo-admin-token}"
AMOUNT="${AMOUNT:-25000000}" # 25.000000 USDT in minor units
PAUSE="${PAUSE:-5}"          # seconds to look at the checkout page before paying
# Anvil's second dev account: the "customer". Public test key, devnet only.
PAYER=0x70997970C51812dc3A010C7d01b50e0d17dc79C8
PAYER_KEY=0x59c6995e998f97a5a0044966f0945389dc9e86dae88c7a8412f4603b6b78690d
USDT=0x5FbDB2315678afecb367f032d93F642f64180aa3

step() { printf '\n\033[1m==> %s\033[0m\n' "$*"; }
field() { sed -n "s/.*\"$1\":\"\([^\"]*\)\".*/\1/p"; } # tiny JSON reader, no jq needed
cast() { docker compose exec -T anvil cast "$@" --rpc-url http://localhost:8545; }

step "Starting Postgres, Anvil, mock tokens, API and watcher"
docker compose up -d --build api watcher
healthy() { [ "$(curl -fsS "$API/healthz" 2>/dev/null)" = ok ]; }
for _ in $(seq 1 60); do healthy && break; sleep 1; done
healthy || { echo "No stablepay API at $API. If another program uses that port, run with API_PORT=18080. Logs: docker compose logs api" >&2; exit 1; }

step "Creating a merchant"
merchant=$(curl -fsS -X POST "$API/v1/merchants" -H "Authorization: Bearer $ADMIN_TOKEN" \
  -d '{"name":"Demo Shop","webhook_url":"http://webhook-receiver:9000/webhooks/stablepay"}')
API_KEY=$(echo "$merchant" | field api_key)
SECRET=$(echo "$merchant" | field webhook_secret)
echo "merchant API key: ${API_KEY:0:16}…  (shown once, stored hashed)"

step "Starting the example webhook receiver with the merchant's secret"
WEBHOOK_SECRET="$SECRET" docker compose --profile receiver up -d --build webhook-receiver

step "Creating an invoice for $AMOUNT USDT minor units"
invoice=$(curl -fsS -X POST "$API/v1/invoices" -H "Authorization: Bearer $API_KEY" \
  -H "Idempotency-Key: demo-order-$(date +%s)" \
  -d "{\"amount\":\"$AMOUNT\",\"token\":\"USDT\",\"expires_in_seconds\":900}")
ID=$(echo "$invoice" | field id)
ADDRESS=$(echo "$invoice" | field deposit_address)
echo "invoice:  $ID"
echo "address:  $ADDRESS"
echo "checkout: $API/pay/$ID   <- open this in a browser"
sleep "$PAUSE"

step "Customer pays from a test wallet"
cast send "$USDT" "mint(address,uint256)" "$PAYER" "$AMOUNT" --private-key "$PAYER_KEY" >/dev/null
cast send "$USDT" "transfer(address,uint256)" "$ADDRESS" "$AMOUNT" --private-key "$PAYER_KEY" | grep -E "^(transactionHash|blockNumber)" || true

step "Waiting for confirmations (12 blocks at 2s each)"
last=""
for _ in $(seq 1 90); do
  status=$(curl -fsS "$API/v1/invoices/$ID" -H "Authorization: Bearer $API_KEY" | field status)
  if [ "$status" != "$last" ]; then echo "$(date +%T) status: $status"; last=$status; fi
  [ "$status" = confirmed ] && break
  sleep 1
done
[ "$status" = confirmed ] || { echo "invoice did not confirm; see: docker compose logs watcher" >&2; exit 1; }

step "Webhooks the merchant received (signature verified by the receiver)"
sleep 3
docker compose --profile receiver logs --no-log-prefix webhook-receiver | grep -E "event|fulfil|rejected" || true

step "Reconciling the ledger with on-chain balances"
docker compose run --rm --no-deps watcher reconcile

step "Done. Stop everything with: make down"
