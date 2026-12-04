# AGENTS.md - ekilied daemon

Operating notes for contributors and AI agents working in this repository.

## Rules

- Never use em dashes (U+2014) in code, comments, docs, commit messages or PR
  descriptions.
- Use `rg` (ripgrep) for searches instead of `grep`.
- The daemon runs as root. Every file operation must validate paths and preserve
  ownership and permissions.
- Treat jobs as at-least-once. Handlers must be idempotent and safe to retry.
- Keep `ssh_key_add` and `ssh_key_remove` working as compatibility wrappers
  around the desired-state SSH key manager.

## Verification

Run from this directory before committing:

```
gofmt -w ./cmd ./internals ./pkg
go vet ./...
go test ./...
```

## Layout

- `cmd/ekilied/` daemon entry point.
- `internals/daemon/` WebSocket client, registration, heartbeat, Docker.
- `internals/jobengine/` job execution and per-action handlers.
- `internals/config/` environment and YAML configuration.
- `internals/models/` SQLite models.
- `pkg/database/` SQLite connection and migrations.

## SSH key invariant

`authorized_keys` is reconciled from the latest desired state, not mutated by
independent add/remove jobs. Every key action is serialized per daemon and
versioned. Managed keys are tracked per account in
`/var/lib/ekilied/ssh_keys.json`; keys the daemon did not install are never
removed.

## DNS invariant

DNS repair runs from the daemon process every five minutes, so it does not
depend on the control plane. It probes public resolvers directly, leaves
working custom DNS untouched, and restores the previous configuration if the
new one does not fix resolution. Heartbeats carry `dns_ok`, resolvers, check
time, latency and the last error.
