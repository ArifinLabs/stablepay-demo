# Thin wrappers. Each target is one or two commands, so on Windows without
# make you can run the same thing in Git Bash (e.g. `bash scripts/demo.sh`).

TEST_DB_URL ?= postgres://stablepay:stablepay@localhost:55432/stablepay?sslmode=disable
LINT_IMAGE  ?= golangci/golangci-lint:v2.16.0

.PHONY: up down demo logs test test-db test-integration contracts lint fmt

up: ## start Postgres, Anvil, mock tokens, API and watcher
	docker compose up -d --build api watcher

down: ## stop and delete the local stack (and its data)
	docker compose --profile receiver down -v

demo: ## run one full payment end to end on Anvil
	bash scripts/demo.sh

logs:
	docker compose logs -f api watcher

test: ## unit tests (database tests skip without TEST_DATABASE_URL)
	go test ./...

test-db: ## all unit tests, including those that need Postgres
	bash scripts/test-db.sh go test -count=1 ./...

contracts: ## build and test the mock tokens
	cd contracts && forge build && forge test

test-integration: contracts ## end-to-end test against a local Anvil node
	bash scripts/test-db.sh go test -count=1 -tags integration -v ./test/integration/...

lint:
	docker run --rm -v "$(CURDIR):/src" -w /src $(LINT_IMAGE) golangci-lint run ./...

fmt:
	gofmt -w cmd internal examples test web
