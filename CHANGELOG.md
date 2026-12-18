# Changelog

All notable changes to this project will be documented in this file.


## [Unreleased]

## [1.2.0] - 2026-12-19

### Security

- **Outbound crawling policy** — Requests go only to public unicast addresses, for IPv4 and IPv6. A host name is resolved, checked and dialed in one step, which closes the DNS-rebinding route to internal services; redirects are checked the same way. A configured `HTTP_PROXY` or `HTTPS_PROXY` now fails closed, with a warning at start-up (PR #32)
- **Release supply chain** — Workflow actions are pinned to commit SHAs and base images to digests, workflow permissions are explicit, the release tag is passed through an environment variable and validated, and the container runs as a non-root user (PR #33)

### Changed

- **Go 1.27** — `go.mod` and the release and Docker builds move off Go 1.22, which is out of support (PR #33)
- **HTML pages only** — A response that is not `text/html` or `application/xhtml+xml`, or whose status is not 2xx, is an error and is not crawled (PR #32)
- **Pacing** — Every attempt is followed by a pause; failures back off exponentially up to 10 minutes and honor `Retry-After` up to 15 minutes, so a broken or rate-limiting site is not flooded (PR #32)
- **Ports allowed** — Root URLs and links may carry a port (PR #32)
- **Worker-local links** — Each worker keeps its own links; the shared queue that could panic or mix links between workers is gone (PR #32)
- **Pre-release tags** — Publish a GitHub pre-release and skip the Docker image instead of failing the build (PR #33)

### Added

- **CI on every pull request** — Formatting, `go vet` and `go test -race` run on each pull request and on pushes to `main` (PR #33)
- **`SHA256SUMS`** — Each release carries checksums for its archives (PR #33)

## [1.1.1] - 2026-08-01

### Bug Fixes

- **Concurrent map crash** — Blacklist map was iterated in `isBlacklisted` without a lock while `removeAndBlacklist` wrote it under `mu`, causing a `fatal error: concurrent map iteration and map write` panic after a few hours with `concurrency > 1`. The blacklist now has a dedicated `sync.RWMutex` (`blMu`), decoupled from `mu` (which guards `links`) so reads never deadlock with the locked `extractURLs` call path.

## [1.1.0] - 2026-06-09

### Features

- **Concurrent crawling** — Configurable concurrent workers (default: 3) with mutex-protected shared state ([#10], PR #21)
- **Graceful shutdown** — SIGINT/SIGTERM cancellation propagates through all goroutines via `context.Context` ([#8], PR #17)
- **SSRF protection** — Blocks loopback, RFC1918, link-local, and IPv6 ULA addresses; limits redirects to 5 ([#13], PR #20)

### Bug Fixes

- **Recursive crawl → iterative loop** — Eliminates stack overflow risk from unbounded recursion in `browseFromLinks` ([#7], PR #15)
- **Config validation** — Rejects invalid config (empty root URLs, invalid sleep range) with descriptive errors ([#9], PR #16)
- **Timeout flag override** — CLI `--timeout` default sentinel changed from `0` to `-1` to preserve config value ([#9], PR #16)
- **Response body truncation** — `Read(buf)` replaced with `io.ReadAll(io.LimitReader)` to capture full response up to 1 MB ([#12], PR #14)
- **Regex recompilation** — `regexp.MustCompile` moved to package-level vars, compiled once instead of every call ([#12], PR #14)

### Miscellaneous

- **Code quality sweep** — `math/rand/v2`, blacklist map for O(1) lookup, updated user agents (2025-era), `--version` flag with ldflags injection ([#11], PR #19)
- **Module import paths** — Fixed to use `github.com/calpa/urusai` consistently

[v1.1.0]: https://github.com/calpa/urusai/compare/v1.0.3...v1.1.0
[v1.1.1]: https://github.com/calpa/urusai/compare/v1.1.0...v1.1.1
[v1.2.0]: https://github.com/calpa/urusai/compare/v1.1.1...v1.2.0
[Unreleased]: https://github.com/calpa/urusai/compare/v1.2.0...HEAD
