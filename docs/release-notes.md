# Release notes

Self-update ships the daemon binary to every fleet host, so dependency and
runtime changes are called out here before a release is tagged.

## Unreleased

### Dependencies

- Replaced `github.com/docker/docker v27.0.0+incompatible` with the tagged
  modules `github.com/moby/moby/client v0.6.3` and
  `github.com/moby/moby/api v1.57.0`. Container summaries now use
  `container.Summary` and `container.PortSummary`; log demultiplexing uses
  `github.com/moby/moby/api/pkg/stdcopy`.
- Upgraded `github.com/shirou/gopsutil` from v3 to v4.
- Updated Go modules across the tree, including `gorm.io/gorm`, OpenTelemetry,
  `golang.org/x/sys`, `golang.org/x/text`, and the pure-Go SQLite stack.
- The module now declares Go 1.26 or newer.
- No `+incompatible` requirements remain.

### CI and supply chain

- Added `govulncheck ./...` on every push and pull request, with a weekly
  scheduled scan.
- Added cross-build checks for Linux amd64/arm64 and macOS arm64.
- Added weekly Dependabot updates for Go modules and GitHub Actions.

### Verification

- Docker list and log streaming paths are covered against a stub Engine API in
  the normal test suite. Live `dockerd` verification still belongs in the
  release checklist for hosts that run Docker.
