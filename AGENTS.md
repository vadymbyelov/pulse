# Repository Guidelines

## Project Scope

Build a service monitoring and incident dashboard for teams to monitor websites and APIs, investigate outages, and publish a public status page. Version one includes account login, HTTP monitors, scheduled checks, uptime and latency charts, incident history, and live browser updates.

Keep monitoring in one location with a small, fixed set of check settings. The demo must show a sample service failing, detection opening an incident, the public status page updating, and recovery being recorded.

## Project Structure & Module Organization

The repository starts empty; the following layout is proposed, not yet implemented:

- `cmd/pulse/`: application entry point.
- `internal/`: packages for authentication, monitors, scheduling, incidents, persistence, and HTTP handlers.
- `web/`: browser assets and templates for the dashboard and status page.
- `migrations/`: versioned database schema changes.
- `testdata/`: test fixtures; place Go tests beside the code they exercise.

Keep HTTP handling, check execution, and database access separate. Choose and document the database and browser stack when scaffolding.

## Build, Test, and Development Commands

After initializing the Go module and application entry point, use:

- `go run ./cmd/pulse`: run locally.
- `go build ./cmd/pulse`: compile the application.
- `go test ./...`: run all Go tests.
- `go test -race ./...`: detect concurrency issues.
- `go vet ./...`: run static checks.
- `gofmt -w .`: format Go source.

Document migration commands, required configuration, and any frontend tooling when introduced.

## Coding Style & Naming Conventions

Use standard Go formatting with tabs through `gofmt`. Keep package names short and lowercase; use mixed-case Go identifiers and descriptive filenames. Pass `context.Context` through checks and database operations. Bound worker concurrency, set HTTP timeouts, and make shutdown cancel outstanding work.

## Testing Guidelines

Use Go's `testing` package, `*_test.go` files, and `TestXxx` functions. Use `httptest` for controlled HTTP failures and recovery. Cover timeouts, cancellation, incident deduplication, account isolation, and status updates. Avoid external websites and arbitrary sleeps. No coverage threshold is established yet.

## Commit & Pull Request Guidelines

No Git history or commit convention exists yet. Use concise, imperative commit subjects. PRs should describe behavior changes, validation performed, configuration or migration steps, and linked issues when applicable. Include screenshots for visible dashboard changes.

## Security & Configuration

Keep credentials out of source control. Validate monitor destinations against SSRF, including redirects. Expose only intended public status information; protect account data and authenticated operations.

## Agent skills

### Issue tracker

Pulse tracks work in GitHub Issues. See `docs/agents/issue-tracker.md`.

### Domain docs

Pulse uses one glossary and one directory for architecture decisions.
See `docs/agents/domain.md`.
