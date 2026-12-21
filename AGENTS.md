# Agents Guide for statsd_exporter

This document captures patterns, conventions, and preferences observed from
maintainer reviews and repository tooling in `prometheus/statsd_exporter`.
Use it alongside [CONTRIBUTING.md](CONTRIBUTING.md) and [README.md](README.md)
to align contributions with what maintainers expect.

---

## Before Opening a PR

Maintainer review capacity on this repository is very limited. Speculative PRs
that skip design alignment, duplicate open work, or have not been validated
locally create significant review overhead and may be closed without detailed
review.

- **Check open PRs first:** Search open pull requests before starting work. Do
  not open competing PRs for an issue that already has an active PR.
- **Discuss non-trivial changes on an issue first:** For new features, semantic
  changes (such as glob/FSM matching rules or new protocol extensions), or
  non-trivial design choices, open or comment on the GitHub issue and wait for
  maintainer alignment before writing code.
- **Run the full test suite and linter locally:** Never open or update a PR
  without running `go test -race ./...` and `make lint` locally and confirming
  existing tests pass.
- **Keep the PR description accurate:** When review feedback changes flags,
  APIs, or design, update the PR description so it matches the final
  implementation rather than an earlier revision.

---

## Repository Overview

- Default branch is `master`.
- Language: Go (see `go.mod` for the minimum module version; CI and release
  builds also pin Go in `.github/workflows/ci.yml`,
  `.github/workflows/golangci-lint.yml`, and `.promu.yml`).

Key packages:

- `main.go` — CLI flags (`kingpin`), HTTP server (`/metrics`, `/-/healthy`,
  `/-/ready`, and optional `--web.enable-lifecycle` endpoints `/-/reload`,
  `/-/quit`, `/-/clear`), SIGHUP config reloader, and wiring.
- `pkg/listener/` — UDP, TCP, and Unixgram StatsD listeners and UDP packet
  queueing.
- `pkg/line/` — StatsD line parser and tagging extensions (DogStatsD, InfluxDB,
  Librato, SignalFx).
- `pkg/event/` — Parsed event types and event handler/queueing interfaces.
- `pkg/mapper/` and `pkg/mapper/fsm/` — Mapping YAML configuration, glob FSM
  matching, regex matching, template formatting, and label/metric escaping.
- `pkg/mappercache/` — Mapping cache implementations (`lru` and
  `randomreplacement`).
- `pkg/exporter/` — Event processing loop (`Exporter.Listen`), mapping
  application, conflict tracking, and lifecycle operations.
- `pkg/registry/` — Dynamic Prometheus metric vector registry, label hashing,
  TTL expiration (`RemoveStaleMetrics`), and `ClearMetrics`.
- `pkg/relay/` — Optional UDP StatsD line relay.
- `pkg/metrics/`, `pkg/address/`, `pkg/clock/` — Internal metric holders,
  listen address parsing, and clock abstraction for deterministic time tests.

Repository layout rules:

- Do not add new packages under `pkg/` (see `pkg/README.md`).
- Several files (`Makefile.common`, `.yamllint`, `.github/dependabot.yml`, and
  workflows with `# This action is synced from https://github.com/prometheus/prometheus`)
  are synced from `prometheus/prometheus` by `prombot`. Do not modify them here
  for generic changes; propose those changes in `prometheus/prometheus`.

---

## PR Title Format

Titles should follow `area: short description`, using a prefix that identifies
the subsystem. Examples:

```
mapper: accept single character label names
listener: don't count trailing newline as a line in UDP and unixgram packets
pkg/line: support DogStatsD v1.3 metric timestamp field
exporter: add lifecycle endpoint to clear metrics
build: add distroless image variant
docs: clarify $0 template expansion for glob and regex mappings
```

Common area prefixes: `listener`, `line`, `event`, `mapper`, `mapper/fsm`,
`mappercache`, `exporter`, `registry`, `relay`, `build`, `ci`, `docs`, `chore`.

For performance work, append `[PERF]` to the area segment or use `perf(area):`.

---

## Commits

- Branch from `master` and rebase onto the current `master` if needed.
- Each commit must compile and pass tests independently, except when one commit
  adds a failing test to expose a bug and the next commit fixes the bug.
- Keep commits small and focused. Do not bundle unrelated changes in one commit.
- Sign off every commit with `git commit -s` to satisfy the DCO requirement.
- Do not include unrelated local changes in the PR.

---

## Changelog

User-facing and library-visible changes should include an entry under
`## Unreleased` in [CHANGELOG.md](CHANGELOG.md), linking the PR:

```markdown
* [BUGFIX] Accept single character label names in mapping configuration ([#770](https://github.com/prometheus/statsd_exporter/pull/770))
```

Use one of these prefixes, and keep entries under `## Unreleased` ordered in
this Prometheus order:

```
[CHANGE]      breaking or behavioural change
[FEATURE]     new capability
[ENHANCEMENT] improvement to existing behaviour
[PERF]        performance improvement
[BUGFIX]      bug fix
[SECURITY]    security fix
```

For exported Go package additions or changes, append `[library]` (for example
`[CHANGE][library]`, `[FEATURE][library]`, or `[ENHANCEMENT][library]`). Skip
`CHANGELOG.md` for non-user-facing changes such as docs-only, CI, or test-only
PRs.

---

## Build, Lint, and Test Commands

Run local verification before submitting:

```bash
# Focused unit tests with race detector.
go test -race ./pkg/<package> -run TestName

# Full test suite with race detector.
go test -race ./...

# Format (go fmt + golangci-lint fmt: gofumpt and goimports).
make format

# Lint, license headers, and YAML checks.
make lint
make check_license
make yamllint

# CI-equivalent Go checks (matches .github/workflows/ci.yml) + benchmarks.
make GO_ONLY=1 SKIP_GOLANGCI_LINT=1
```

Note that `make` (default target `all`) runs `common-all` (`precheck`, `style`,
`check_license`, `lint`, `yamllint`, `unused`, `build`, `test`) plus `bench`.
CI pins `golangci-lint` via `make print-golangci-lint-version`.

---

## Tests

- Bug fixes require a regression test that reproduces the bug.
- New behaviour or exported API changes require unit or integration tests
  (`main_test.go`, `bridge_test.go`, `pkg/*/*_test.go`).
- Add tests to existing `*_test.go` files (for example `bridge_test.go`,
  `pkg/line/line_test.go`, `pkg/exporter/exporter_test.go`,
  `pkg/mapper/mapper_test.go`) rather than creating new single-purpose test
  files for one feature or bug fix.
- Test every edge case claimed in the PR description (such as empty lines,
  trailing newlines, out-of-range template captures, and non-matching inputs).
- Verify that every test command you report actually ran tests (check that the
  package contains tests and `-run` matched non-zero tests).
- Tests should mirror realistic StatsD lines, mapping configurations, and
  concurrency patterns (including concurrent ingestion, scrapes, config reloads,
  and clears under `-race`).
- Use only exported APIs in tests where possible — this keeps tests closer to
  real library usage and simplifies review.
- Prefer adding cases to existing table-driven tests over writing new test
  functions, even if the existing test needs minor adjustments to fit the new
  case. Where it helps, convert an existing test into a table-driven test
  rather than duplicating it.
- Inline subtests in their parent test function. Extract a helper only when
  setup or behavior is genuinely reused; do not extract one-off subtests merely
  to avoid indentation.
- For time-dependent, rate-limiting, or TTL tests, prefer deterministic time
  control (`testing/synctest`, available in Go 1.26+, or `pkg/clock`) over
  wall-clock sleeps, and double-check `time.Unix(sec, nsec)` arguments.
- Any change touching a hot path also requires benchmarks (see
  [Performance and Hot-Path Benchmarks](#performance-and-hot-path-benchmarks)).

---

## Library Use and API Compatibility

- As documented in [README.md](README.md#library-packages), the `pkg/...`
  packages carry **no stability guarantees**, and exporter semantic versioning
  is based on impact to exporter users rather than library users.
- Even so, downstream projects import `pkg/...` as a Go library. Keep changes
  to exported Go APIs (`exporter.Registry`, `registry.Registry`, `mapper`,
  `line.Parser`, `listener`, etc.) to a minimum. Prefer source-compatible,
  additive designs over breaking existing method or interface signatures when
  practical.
- Do not expand library APIs for binary-only concerns (for example, wire
  CLI-configured log rate limiting in `main.go` via a `slog.Handler` wrapper
  instead of adding fields and setters to `line.Parser`).
- Prefer construction-time options or constructors over post-construction
  `Set...` setters. Post-construction setters race with `Listen()` and can break
  invariants when attached after metrics already exist.
- Avoid hiding library capabilities behind type assertions in `main.go`; when
  an instrumentation or option applies to a concrete `Registry` rather than
  arbitrary `exporter.Registry` implementations, document that contract clearly.
- If a breaking change to an exported Go API is unavoidable, document it with
  `[CHANGE][library]` in `CHANGELOG.md`.
- Preserve lifecycle and concurrency invariants for library callers:
  - Do not allow calls on `Exporter` (such as channel sends into `Listen()`) to
    block indefinitely before `Listen()` starts or after it exits.
- Properties of a type that are not documented, such as concurrency safety, are
  not guarantees. Check the type's documentation before relying on them.

---

## Performance and Hot-Path Benchmarks

Hot paths include line parsing (`pkg/line`), packet ingestion (`pkg/listener`),
glob FSM / regex mapping and cache lookups (`pkg/mapper`, `pkg/mapper/fsm`,
`pkg/mappercache`), label hashing and registry lookups (`pkg/registry`),
exporter event dispatch (`pkg/exporter`), and line relaying (`pkg/relay`).

**Every change that touches a hot path — whether a feature, bug fix, refactor,
or performance optimization — requires benchmarks:**

- Run existing benchmarks covering the affected path before and after the
  change to demonstrate either the expected improvement (for `[PERF]` PRs) or
  that existing workloads do not regress in latency or allocations.
- If the change introduces new hot-path behavior or code paths not already
  covered, add a benchmark or extend existing benchmarks
  (`line_benchmark_test.go`, `exporter_benchmark_test.go`,
  `pkg/mapper/mapper_benchmark_test.go`, `pkg/registry/registry_bench_test.go`,
  or the relevant package's `*_test.go`).
- Run benchmarks before and after the change using:
  ```bash
  go test -count=6 -benchmem -bench <pattern> <package>
  ```
- Always output benchmark results in raw `benchstat` format in the PR body (and
  review comments), and always include a link to the exact commit(s) (`before`
  and `after`) that the benchmark refers to. Rerun benchmarks and update the
  commit link whenever addressing review comments that touch benchmarked code
  or benchmarks.
- If a subset of benchmark results show a regression, address this or explain
  why the regression is acceptable or not important.
- Avoid unnecessary allocations and redundant work on hot paths (for example,
  do not parse or validate incoming fields that the exporter does not use).
- Protect hot paths from malformed-input amplification: do not unconditionally
  elevate per-line malformed-input logs to `Warn`, double-log at debug level, or
  add unguarded mutex contention and allocations on every malformed packet.
- Reuse allocations in hot paths where possible (slices, buffers). When reusing
  buffers passed across interfaces, document at the interface definition that
  callers must copy the contents and must not retain references.

---

## Code Style

- Follow [Go Code Review Comments](https://go.dev/wiki/CodeReviewComments) and
  the formatting/style section of
  [Go: Best Practices for Production Environments](https://peter.bourgon.org/go-in-production/#formatting-and-style).
- Keep implementations simple: prefer Go 1.26+ standard library primitives
  (such as `strings.SplitSeq`, `log/slog` handler wrappers, and
  `testing/synctest`) and existing dependencies (such as
  `golang.org/x/time/rate`) over custom machinery.
- Avoid duplicating identical logic across sibling code paths (for example, UDP
  and Unixgram packet framing in `pkg/listener`); extract a shared helper so
  implementations do not drift apart.
- New `.go` files must start with the Apache 2.0 license header using
  `// Copyright The Prometheus Authors` **without a year** (`make check_license`
  rejects copyright years `2026` or later).
- State your assumptions.
- Interface and method contracts: when ownership, lifetime, concurrency, or
  blocking/latency characteristics (such as holding the event loop on large
  metric sets) matter, document them at the interface/method definition, not
  just in the implementation.
- All exported objects must have a doc comment.
- All comments must start with a capital letter and end with a full stop.
- Use `log/slog` for structured logging, and keep log messages accurate to what
  actually happened (for example, do not log `"Dropped ..."` when the parser
  recovered from a malformed field and still emitted an event).
- Keep exporter metric names and help text accurate and aligned with
  [Prometheus metric naming best practices](https://prometheus.io/docs/practices/naming/);
  ensure the name and help text match what the code actually measures (for
  example, metric vectors vs active time series vs received lines).
- Run `make format` and `make lint` before submitting. The repository enforces
  `gofumpt` (`group-params: true`), `goimports` (local prefix
  `github.com/prometheus/statsd_exporter`), `govet` (`enable-all`),
  `staticcheck`, `nakedret`, and `whitespace`. Fix linter findings rather than
  suppressing them with `//nolint` unless there is a clear false positive.
- Use `//nolint:linter1[,linter2,...]` sparingly; prefer fixing the code.

---

## Configuration and Documentation

- Mapping YAML unmarshaling rejects unknown fields. When changing mapping
  options, CLI flags, HTTP endpoints, or tag parsing behavior, update
  [README.md](README.md) and [config.example.yml](config.example.yml) as
  appropriate.
- Keep `glob` (FSM) and `regex` matching documentation and tests precise about
  their semantic differences (for example, `$0` expands to the full metric name
  in `glob` mappings, whereas in unanchored `regex` mappings it is regex match
  group 0).
- Run `make yamllint` after editing any YAML files.

---

## Linking Issues and Scope Discipline

- Use GitHub closing keywords in the PR body so the linked issue closes
  automatically on merge:
  ```
  Fixes #123
  ```
- Do not include unrelated changes in a PR; make a separate PR instead.
- If a refactor is necessary to make a change, do it in separate commits.
- If a PR is large, split it into preparatory and follow-up PRs and reference
  them with "Part of #NNN" or "Depends on #NNN".

---

## CI / Workflow Changes

- Workflow files must declare explicit GitHub token permissions (for example
  `contents: read`). Missing permissions cause silent 403 failures.
- When updating the Go version in CI, keep `.github/workflows/ci.yml`,
  `.github/workflows/golangci-lint.yml`, and `.promu.yml` consistent.

---

## AI-Assisted Contributions

- Every change merged into `prometheus/statsd_exporter` requires human
  ownership and review. Understand, review, and locally verify every line of
  code and every test claim before opening a PR.
- Open AI-assisted PRs from your own GitHub account, or explicitly state in the
  PR description that you triggered and own the pull request.
- Do not use AI agents to post automated replies, comments, or reviews on
  issues and pull requests; discussions on issues and pull requests are between
  humans.
