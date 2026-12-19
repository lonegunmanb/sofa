# Tasks — Issue #108

## Red First

- [x] Add `TestIssue108_ChainedWorkerFetchesPromotedUpstreamWorkRefWithoutSuffix` real bare-Git test (worker.a promoted work ref; worker.b g1-a1 + rerun g2-a2; own candidate/checkpoint scoped) and confirm it fails on pre-fix code.
- [x] Add ownership-aware scoping unit tests (own candidate/checkpoint, upstream work/candidate, sofa/base, other node, stale-attempt write rejection, legacy empty ownership fallback).
- [x] Add merge input parity test (upstream work base + upstream candidate verbatim; merge target/digest scoped).

## Implementation

- [x] Add `scopeOwnedBranch` / `scopeOwnedBranchWrite` to `attemptScope` using authoritative candidate/checkpoint branch prefixes.
- [x] Extend `attemptScopedGitAdapter` with `runID`/`nodeAddr` ownership context and route all ref reads/writes through ownership-aware scoping.
- [x] Wire ownership context in `SofaWorkerExecutor.resolveGitAdapter` and `SofaMergeTaskExecutor.mergeGitAdapter`.
- [x] Fix `mergeDigestFor` branch reporting to avoid suffixing upstream `CandidateBranch` while keeping merge target scoped.
- [x] Audit `sofa_action_executor.go`, `sofa_trap_poller.go`, and `internal/actor/run/**` for attempt-scoping of refs; record findings (no code change expected where raw adapter/current-node-only scoping is used).

## QC Rework (Round 1)

- [x] QC-001: preserve explicit input/restore refs verbatim in `ResolveBranchSHA`, `PrepareWorkspace`, and `BuildMigrationStart.SourceBranch` while retaining ownership scoping and stale-write fences for own outputs.
- [x] QC-001 regressions through `Execute` in `sofa_worker_executor_scope_issue108_unit_test.go`: own-namespace candidate as `UpstreamRef`; historical checkpoint fetch + migration source + materialized previous-epoch workspace; merge own-namespace historical `BasedSource` + foreign candidate.
- [x] QC-002: keep `RebaseCandidate` target on the read path (no stale write fence); add `TestIssue108_RebaseCandidateHistoricalTargetStaysReadOnly`.
- [x] QC-003: move real Git subprocess tests to `//go:build integration` file driving `SofaWorkerExecutor.Execute` / `SofaMergeTaskExecutor.Execute` with real `git.CLIAdapter`; keep pure ownership tests in the default unit tier.
- [x] QC-004: correct summary root cause, wiring, and test descriptions (baseline `scopeBranch` already exempted `sofa/base/**`; `SofaTrapPoller` uses `ExecutionEnv` engines via `newProbeRunner`; `IntegrateCandidateAt` fallback calls wrapper methods).

## Verification

- [x] Run targeted `go test -race -count=1 ./internal/worker/runner`.
- [x] Run `golangci-lint run ./internal/worker/runner/...`.
- [x] Update existing scope tests if their expectations encoded the buggy upstream-work suffix behavior.
- [x] Write `/.sofa/artifacts/summary.md` with `## Production Wiring` and `## Rerun & Compat Tests`.
