#!/usr/bin/env bash
# Runs a command with TEST_DATABASE_URL pointing at a throwaway Postgres.
# Reuses $TEST_DATABASE_URL if already set (as in CI).
set -euo pipefail

if [ -z "${TEST_DATABASE_URL:-}" ]; then
  if ! docker ps --format '{{.Names}}' | grep -qx stablepay-test-pg; then
    docker rm -f stablepay-test-pg >/dev/null 2>&1 || true
    docker run -d --name stablepay-test-pg -p 127.0.0.1:55432:5432 \
      -e POSTGRES_USER=stablepay -e POSTGRES_PASSWORD=stablepay -e POSTGRES_DB=stablepay \
      postgres:17-alpine >/dev/null
    for _ in $(seq 1 30); do
      docker exec stablepay-test-pg pg_isready -U stablepay >/dev/null 2>&1 && break
      sleep 1
    done
  fi
  export TEST_DATABASE_URL="postgres://stablepay:stablepay@localhost:55432/stablepay?sslmode=disable"
fi
exec "$@"
