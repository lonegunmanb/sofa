# Feature Specification — Slice 193: dependency graph snapshot and bounded fast-clock environment

## Summary

Establish the Stage 13 Stage-A objective baseline. Two deliverables:

1. A committed, automated `go list -json -deps ./nib/... ./internal/...` package dependency
   snapshot that records the real direct import graph plus the transitive Stage 13 unwind targets
   (`hcl`, `go-cty`, `golden`, `nib/plan`, `nib/actor/config`, and the legacy `sofa/internal`
   execution stack) for every `nib` package.
2. Bounded fast-clock environment variables in `nib/actor/registry` and `nib/actorrt` so the
   Stage 13 chaos suite can shrink liveness and retry windows without editing production
   constants.

## Goals

- `tests/arch` compares the live dependency graph against
  `tests/arch/testdata/nib_dependency_snapshot.json`; an intended change is accepted only by
  regenerating with `-update`.
- The snapshot lists, per `nib` package, its filtered direct imports and the tracked targets it
  reaches transitively, so slice `199`–`201` have an objective unwind checklist.
- `[NIB001]` (no `nib -> sofa/internal`) is asserted directly at graph level, independently of
  `cmd/nibboundary`.
- Registry liveness defaults honour `NIB_REGISTRY_HEARTBEAT_INTERVAL`,
  `NIB_REGISTRY_SUSPECT_TIMEOUT`, `NIB_REGISTRY_PROBE_INTERVAL` and
  `NIB_REGISTRY_DEAD_THRESHOLD`.
- The actor runtime outbox reminder cadence honours `NIB_OUTBOX_RETRY_BASE`.
- With every variable unset, every timeout, retry and threshold is byte-for-byte the `4737adb`
  production value (`5s`, `15s`, `3s`, `3`, `5s`).
- Malformed, zero, negative, below-floor and above-ceiling values fall back to the production
  default, never to a busy-wait or panic.

## Non-Goals

- No change to `DefaultHeartbeatInterval`, `DefaultSuspectTimeout`, `DefaultProbeInterval`,
  `DefaultDeadThreshold` or `protocol.DefaultOutboxRetryPeriod`.
- No package relocation, no Actor state-machine change, no scheduler change.
- No production test backdoor (no `FAKE_GPU`-style branch), no chaos suite implementation.
- No `nib/actor/gen/**` edits: generated actors are produced by `specgen`, never hand-edited.
- No environment variable may affect resolved values when an explicit `Options` value is set.

## User Stories

### US1 — Stage C has an objective dependency baseline

As the engineer who will move HCL/DAG/Git packages back to `sofa/internal`, I can read the
committed snapshot and see exactly which `nib` packages depend on `golden`/`hcl`/`go-cty` and on
`nib/plan`/`nib/actor/config`, so the unblocking order in slices `199`–`201` is evidence-based.

Acceptance:
- `go test ./tests/arch` fails if any `nib`/`internal` direct import or tracked transitive target
  changes without an intentional snapshot regeneration.
- The snapshot fails loudly if `nib` ever imports `sofa/internal`.

### US2 — Chaos can accelerate liveness without touching production defaults

As the chaos-suite author, I can export the five `NIB_*` variables and get the fast windows
(`400ms`, `1200ms`, `400ms`, `2`, `200ms`) in the registry actor and actor runtime.

Acceptance:
- `NewProcessRegistryActor(Options{})` with the variables set reports the fast values.
- Explicit `Options` fields win over the environment.
- Invalid values leave the production defaults untouched.

## Requirements

- **R1** The arch test runs `go list -json -deps ./nib/... ./internal/...` from the module root,
  memoises the result once per test binary and produces deterministic JSON.
- **R2** Direct imports in the snapshot keep every `github.com/lonegunmanb/sofa/...` import plus
  the tracked external prefixes; everything else is filtered out to avoid stdlib/third-party churn.
- **R3** Transitive target detection is a graph closure over the same `go list -deps` output.
- **R4** Registry env resolution bounds intervals to `[50ms, 10m]` and the DEAD threshold to
  `[1, 100]`; anything outside falls back to the default.
- **R5** Outbox retry base bounds to `[10ms, 5m]`; anything outside falls back to
  `protocol.DefaultOutboxRetryPeriod`.
- **R6** Resolution is per-field: a set explicit option never gets overwritten by the environment.

## Success Criteria

- `go test ./nib/actor/registry/... ./nib/actorrt/... ./tests/arch/... -count=1` is green.
- `go run ./scripts/check-go-quality.go` is green (gofmt, vet, `nibboundary ./nib/...`,
  golangci-lint `funlen <= 80` / `gocognit <= 30`, `go test ./... -count=1`).
- The committed snapshot contains a non-empty `nib` coupling list for `hcl`, `go_cty`, `golden`,
  `nib_plan` and `nib_actor_config`, and an empty `sofa_internal` list.
