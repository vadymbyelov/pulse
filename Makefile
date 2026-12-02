# Pulse's command shortcuts, similar to a small collection of Gradle tasks.
# Recipe lines require real tabs. .PHONY marks actions rather than output files.
# The Go build cache is kept inside ignored .local/ for workspace-friendly builds.
.PHONY: build test test-web race vet dev demo db db-test integration backup
export GOCACHE ?= $(CURDIR)/.local/go-build
# Compile both binaries. This does not start servers or run database migrations.
build:
	go build -o bin/pulse ./cmd/pulse
	go build -o bin/demo ./cmd/demo
# Run Go, browser-logic, and database-setup regressions. PostgreSQL integration
# skips without its dedicated DSN. Node and Python tests use built-in runners;
# the setup tests mock SQL and never contact a real database or start Docker.
test:
	go test ./...
	node --test web/app.test.cjs
	python3 -B -m unittest discover -s scripts -p '*_test.py'
# Exercise browser-state behavior without launching a server or a real browser.
test-web:
	node --test web/app.test.cjs
# Run tests with Go’s data-race instrumentation, similar in spirit to a
# concurrency correctness checker. Network tests need loopback-listening access.
race:
	go test -race ./...
# Run Go’s static analyzer for suspicious constructs; this does not execute tests.
vet:
	go vet ./...
# Load local development settings and run Pulse (migrations occur at startup).
dev:
	./scripts/dev
# Run the reversible sample HTTP service in the foreground.
demo:
	go run ./cmd/demo
# Provision only Pulse’s development role/database in the existing PostgreSQL.
db:
	python3 scripts/database.py setup
# Provision the separate database and restricted role used by integration tests.
db-test:
	python3 scripts/database.py setup-test
# Load the generated test-only DSN and force a fresh, race-instrumented test run.
# These commands share one shell line so the exported environment reaches Go.
integration:
	set -a; . ./.local/test.env; set +a; go test -race -count=1 ./internal/server ./internal/store
# Write a private PostgreSQL custom-format dump of pulse onto the host.
backup:
	python3 scripts/database.py backup
