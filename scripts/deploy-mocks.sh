#!/bin/sh
# Deploys MockStablecoin as USDT and USDC to a local Anvil node, once.
# Runs inside the Foundry container (see docker-compose.yml).
set -eu

RPC_URL="${RPC_URL:-http://localhost:8545}"
USDT=0x5FbDB2315678afecb367f032d93F642f64180aa3
USDC=0xe7f1725E7734CE288F8367e1Bb143E90bb3F0512
# Anvil's first dev account. Public test key; it only ever holds devnet ETH.
ANVIL_KEY=0xac0974bec39a17e36ba4a6b4d238ff944bacb478cbed5efcae784d7bf4f2ff80

if [ "$(cast code "$USDT" --rpc-url "$RPC_URL")" != "0x" ]; then
  echo "mock tokens already deployed"
  exit 0
fi

forge script script/DeployMocks.s.sol --rpc-url "$RPC_URL" --broadcast --private-key "$ANVIL_KEY"

for addr in "$USDT" "$USDC"; do
  if [ "$(cast code "$addr" --rpc-url "$RPC_URL")" = "0x" ]; then
    echo "expected a contract at $addr; was something else deployed first?" >&2
    exit 1
  fi
done
echo "USDT=$USDT USDC=$USDC"
