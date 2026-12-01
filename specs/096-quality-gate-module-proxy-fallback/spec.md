# Feature Specification: Quality Gate Module Proxy Fallback

**Feature Branch**: `096-quality-gate-module-proxy-fallback`
**Created**: 2026-12-01
**Status**: Draft
**Input**: QA gate `go_quality` (`go run ./scripts/check-go-quality.go`) hangs until its timeout in
egress-filtered sandboxes because the default `GOPROXY` (`https://proxy.golang.org,direct`) is
blackholed and the module cache is empty.

## Problem Statement

The `go_quality` gate runs, in order: `gofmt` check, `go vet ./...`, and `go test ./... -count=1`.
Both `go` commands must download the module graph on a cold cache. In an environment where
`proxy.golang.org` (and `sum.golang.org`) blackhole connections rather than refusing them, the
downloads stall until the gate's own timeout expires. The failure surfaces as `exit_code=1` with
`timed_out=true` and a stderr containing only a handful of `go: downloading …` lines, which is
indistinguishable from a genuine code-quality failure and gives the operator no actionable signal.

The gate is a repository-owned script, so the resolution policy can live in-repo and be tested
deterministically. This behaviour is deliberately **outside** the scope of feature 095 (post-QC
squash publish) and is specified separately so that neither slice's contract is muddied.

## Actors

- **Operator / CI runner**: invokes `go run ./scripts/check-go-quality.go` and needs a fast,
  actionable verdict instead of an opaque timeout.
- **Patch author**: needs the gate to keep failing on real formatting/vet/test defects, with no
  behavioural drift on healthy networks or behind corporate proxies.
- **Supply-chain reviewer**: needs the fallback to preserve content pinning and to never silently
  trust unverified module bytes.

## User Stories

### US-1 — Gate completes on a cold cache behind blocked egress (P1)

As an operator running the quality gate in an egress-filtered sandbox, I want the gate to reach a
working module source automatically, so that a network restriction is not reported as a code-quality
failure.

**Acceptance scenarios**

1. **Configured proxy reachable** — Given `GOPROXY` answers, when the gate runs, then no override is
   applied, no notice is printed, and vet/test behave exactly as before.
2. **Configured proxy unreachable, fallback reachable** — Given the configured chain does not answer
   and a configured fallback mirror does, when the gate runs, then the child `go` commands use that
   mirror, `GOSUMDB=off` is applied, and one notice line naming both the rejected chain and the
   selected mirror is printed to stderr.
3. **First fallback fails, later fallback works** — Then the later one wins, because mirror selection
   is confirmed by a real download rather than a health probe alone.
4. **Nothing works** — Then every candidate is attempted in order, each failure is reported with the
   `GOPROXY` that was tried, and the run finishes against the operator's own configuration so the real
   `go` error surfaces rather than a silent stall.
5. **`GOPROXY=off`** — Then the gate never probes and never overrides; an explicitly offline run is
   honoured.
6. **Chain without probeable elements** — Given a chain of only `direct` (or only `off`), then the
   gate cannot judge reachability and leaves the environment untouched, honouring the operator's
   explicit choice.

### US-2 — Deterministic, offline test coverage (P1)

As a maintainer, I want the resolution policy covered by `go test ./...` with injected probes, so
that no branch depends on real network access.

**Acceptance scenarios**

1. Every branch (unchanged / fallback / no-candidate / `off` / unprobeable-only) is asserted with a
   fake probe function; no test performs external I/O.
2. The default probe is exercised against `httptest` servers for the reachable, server-error and
   connection-refused cases.

### US-3 — No supply-chain regression (P1)

As a supply-chain reviewer, I want the fallback to never weaken content pinning, so that a mirror
cannot substitute module bytes.

**Acceptance scenarios**

1. Module contents remain pinned by the committed `go.sum`; `-mod=readonly` (the default in module
   mode) makes a module missing from `go.sum` a hard error instead of a silent addition.
2. `GOSUMDB=off` is applied **only** when a fallback is selected, and only disables the checksum
   database lookup — `go.sum` verification still runs on every module.

## Failure and Recovery

- **Fallback mirror also blocked mid-run**: the child `go` command fails loudly with its own error;
  the gate reports `go vet ./...`/`go test ./...` failure. The operator sets
  `SOFA_GO_MODULE_PROXY_FALLBACKS` (or `GOPROXY`) to a reachable mirror.
- **False override behind a slow corporate proxy**: the probe is bounded (4s by default) and only
  orders candidates; a working proxy is still attempted (last rather than first) and wins as soon as
  its download succeeds. An explicit `GOPROXY`/`GOSUMDB` always wins, and every notice line names what
  changed.
- **Regression in gate semantics**: `gofmt`, `go vet`, `go test` remain the sole pass/fail authority;
  the resolver may only change `GOPROXY`/`GOSUMDB` in the child environment.

## Out of Scope

- Vendoring, `GOFLAGS`/`GONOSUMDB` changes, module-graph pruning, or any `go.mod`/`go.sum` edit.
- Retry/backoff loops, proxy authentication, or mirror content policies.
- Changing what the gate checks, or its output format on success.
