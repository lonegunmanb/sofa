# Tasks — Issue #108

## Red First

- [ ] Add `TestIssue108_ChainedWorkerFetchesPromotedUpstreamWorkRefWithoutSuffix` real bare-Git test (worker.a promoted work ref; worker.b g1-a1 + rerun g2-a2; own candidate/checkpoint scoped) and confirm it fails on pre-fix code.
- [ ] Add ownership-aware scoping unit tests (own candidate/checkpoint, upstream work/candidate, sofa/base, other node, stale-attempt write rejection, legacy empty ownership fallback).
- [ ] Add merge input parity test (upstream work base + upstream candidate verbatim; merge target/digest scoped).

## Implementation

- [ ] Add `scopeOwnedBranch` / `scopeOwnedBranchWrite` to `attemptScope` using authoritative candidate/checkpoint branch prefixes.
- [ ] Extend `attemptScopedGitAdapter` with `runID`/`nodeAddr` ownership context and route all ref reads/writes through ownership-aware scoping.
- [ ] Wire ownership context in `SofaWorkerExecutor.resolveGitAdapter` and `SofaMergeTaskExecutor.mergeGitAdapter`.
- [ ] Fix `mergeDigestFor` branch reporting to avoid suffixing upstream `CandidateBranch` while keeping merge target scoped.
- [ ] Audit `sofa_action_executor.go`, `sofa_trap_poller.go`, and `internal/actor/run/**` for attempt-scoping of refs; record findings (no code change expected where raw adapter/current-node-only scoping is used).

## Verification

- [ ] Run targeted `go test -race -count=1 ./internal/worker/runner`.
- [ ] Run `golangci-lint run ./internal/worker/runner/...`.
- [ ] Update existing scope tests if their expectations encoded the buggy upstream-work suffix behavior.
- [ ] Write `/.sofa/artifacts/summary.md` with `## Production Wiring` and `## Rerun & Compat Tests`.
