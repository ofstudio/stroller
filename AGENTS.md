# Repository Guidelines

## Project Structure

Stroller is a single-user Go 1.27 server. `cmd/stroller` listens on `:8080`. Keep logic in `internal/`, recordings under `os.Root`, and sessions and jobs in memory. Edit the embedded Russian mobile UI in `internal/web/static/`.

## Build and Test

- `make dev` runs the server using `.env.dev`.
- `make build` compiles Stroller. Run `gofmt` and `go vet ./...`.
- `make test` runs adjacent `*_test.go` files. Cover fixes with `TestBehavior` regression tests.
- `make test-race` checks for races five times. `make test-integration` records synthetic HLS using Streamlink, FFmpeg and FFprobe.

## Code Comments

Write English comments for every struct, field, function and method, including private declarations, embedded fields, local types, tests and JavaScript functions. Explain callbacks at their call sites. Start Go documentation with the declared name. Describe purpose, behavior, relevant errors, side effects and concurrency guarantees. Keep comments current when code changes.

Declare one field per line. Use short trailing comments for roles, units, ownership, nil semantics and synchronization. Mark logical steps and explain non-obvious decisions inside functions. Avoid restating syntax.

```go
// Manager coordinates active recordings and monitors disk space.
// Safe for concurrent use.
type Manager struct {
    mu   sync.Mutex      // Protects active jobs and completion events
    min  uint64          // Minimum free space in bytes
    jobs map[string]*job // Active recordings by ID
}

// Config contains validated environment settings.
type Config struct {
    Dir            string        // Directory for recorded video files
    MinFree        uint64        // Minimum available disk space in bytes
    Account        *auth.Account // User account and active sessions
    InsecureCookie bool          // Allow session cookies over HTTP
}

// Stop requests graceful termination of the recording.
// Returns fs.ErrNotExist if the recording is no longer active.
func (m *Manager) Stop(id string) error { /* ... */ }

// validTime checks whether the duration fits a positive timer interval.
// A nil duration leaves the recording unlimited.
func validTime(minutes *int) bool { /* ... */ }

// Replay the probe bytes so no media is lost during codec detection.
head := make([]byte, 256<<10)
```

## Logging

Use `log/slog`. Pass the application logger to services and attach stable fields with `With`. Start messages with a subsystem prefix and describe the action or outcome in concise English. Keep variable values in structured `snake_case` fields.

- Follow a recording from acceptance through media processing to completion using `recording_id`. Include relevant counts, byte sizes, durations, deadlines and stop reasons.
- Use INFO for lifecycle events and user actions, WARN for rejected actions, degraded operation and forced stops, ERROR for failures. Keep successful polls and static requests at DEBUG. Log disk state transitions once.
- Log one HTTP outcome with method, escaped request path, status, bytes and duration. Omit client addresses and User-Agent. Keep missing static resources at WARN. Log errors once where their operational context is known.
- Never log credentials, cookies, tokens, request bodies, raw URLs, query strings, command lines or media stderr. For Streamlink failures, extract only known causes, validated hostnames and numeric codes into the final recording event.

```go
log.Info("[recorder] stop requested", "reason", reason)
```

## Changes and Review

Work directly on `dev` without feature branches. Reserve `main` for production releases.

Update `CHANGELOG.md` only when releasing `vX.Y.Z` on `main`. Use dated headings such as `## [0.0.1] - 2026-12-27` and omit the Unreleased section. Describe user-visible features, changes and fixes in concise English. Include technical details only when users need them. Skip internal refactoring, documentation and tooling changes.

Use lowercase imperative subjects like `add recording timer`. Include behavior, issues, checks and relevant mobile screenshots in PRs.

Obtain explicit approval before adding dependencies or configuration parameters, committing, tagging or pushing. Never run local Docker. Keep credentials, recordings and real deployment domains out of Git.
