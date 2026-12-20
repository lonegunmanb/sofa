# Feature Specification: Stage 14 Slice 252 — Community Plugin Guide, `with_tla` Fault-Trace Regression Matrix, and Five-Plugin Final Gate

**Feature Branch**: `252-community-plugin-guide-tla-trace-regression-and-final-gate`
**Status**: Ready for implementation
**Input**: `docs/stage14/README.md`, `docs/stage14/stateless-plugin-and-verified-turn-gate-design.md`, `docs/stage14/252-community-plugin-guide-tla-trace-regression-and-final-gate.md`

## User Scenarios & Testing

### User Story 1 — Replay four historical timing faults and prove TurnGate TLA invariants frame-by-frame (Priority: P1)

A maintainer runs `go test -tags with_tla -race ./nib/session/... -run TestTurnGateRegression` and observes all four historical production faults (`#92` tool drift & subagent leak, `#93` concurrent anonymous out-of-order calls + `ModifiedArgumentsJson` slot stealing, `#94` dual-observer ordering inconsistency + read-only cache poisoning, `#97` broken pre-check chain + cross-pipeline host-tool tailgating + 80% handoff) replayed against the production `GateController`/`TurnGate` adapter. Under `-tags with_tla`, the test captures the NDJSON `TurnGate` transition trace from `SOFA_TLA_TRACE_FILE` and verifies every frame satisfies all safety invariants from `verification/tla/generated/TurnGate.tla`:
`Inv_NoReservationStealing`, `Inv_InFlightAccounting`, `Inv_DualObserverMonotonicDeny`, `Inv_AtMostOnceQuotaCharge`, `Inv_HostToolCausalBarrier` (plus arithmetic/type bounds corresponding to `TypeOK`).

**Independent Test**: The exact command above passes; the trace file contains `machine_type = "TurnGate"` records covering pre/stream/post/model-step/host-tool actions, and every decoded `ctrl` frame satisfies the invariants.

### User Story 2 — Unified cross-language `nib harness verify` acceptance for all five plugins (Priority: P1)

A maintainer runs `go test ./nib/harness/verify/...` and sees explicit subtests for `codex` (Go), `claude` (Python), `copilot` (Go), `agy` (Python), and `nib-harness-echo` (TypeScript). Lean pure-Go containers without local bundles, `uv`, or `node` skip only the affected subtests with explicit environment diagnostics; no external network downloads occur, and `[NIB003]` (no `sofa/internal|cmd|tools|pkg` import from `nib/**`) remains intact.

**Independent Test**: `go test ./nib/harness/verify/... -v` runs each subtest; with available plugin toolchains, each plugin passes `verify.RunVerify`; without toolchains, each subtest reports an explicit skip naming the missing asset/tool.

### User Story 3 — Third-party plugin author documentation and repo indices (Priority: P1)

An external developer reads `docs/harness-plugin-contract.md` and finds `nib.harness.v2`, three plain-language iron laws, copy-ready ~50-line Go/Python/TypeScript templates using only `nib/sdk/*` / `nib-harness-sdk`, a `nib harness verify` local guide, and standalone-repo publishing rules. `nib/README.md` and `AGENTS.md` reflect Stage 14 (`232`–`252`), `[NIB003]`, the `TurnGate` formal lock, and `nib/sdk/*` as the only SDK truth.

**Independent Test**: Documentation review confirms all sections exist and stale `pkg/harnessplugin` / v1 claims are removed.

## Requirements

- **FR-252-01**: Create `nib/session/turn_gate_regression_test.go` in package `session` with tests named `TestTurnGateRegression_*` replaying `#92`, `#93`, `#94`, and `#97` using the production adapter/controller APIs.
- **FR-252-02**: Under `-tags with_tla`, the regression test sets `SOFA_TLA_TRACE_FILE` to a temp path, requires non-empty `TurnGate` NDJSON frames, and verifies every frame against the TurnGate TLA safety invariants (using `nib/contracts/turngate` invariant predicates where keys align, and equivalent key-agnostic accounting for adapter synthetic call keys).
- **FR-252-03**: Create `nib/harness/verify/all_plugins_verify_test.go` verifying `codex`, `claude`, `copilot`, `agy`, and `nib-harness-echo` via `RunVerify`, with explicit environment detection/`t.Skip` for missing `uv`/`node`/local bundles/plugin binaries and zero network downloads or `[NIB003]` violations.
- **FR-252-04**: Rewrite `docs/harness-plugin-contract.md` for `nib.harness.v2` including the three community iron laws, Go/Python/TypeScript minimal templates, `nib harness verify` guide, and independent repo publishing standards.
- **FR-252-05**: Update `nib/README.md` and `AGENTS.md` with Stage 14 (`232`–`252`), `[NIB003]`, TurnGate formal lock, and `nib/sdk/*` truth.
- **FR-252-06**: No out-of-scope changes to generated actors, plugin implementations, or `proofs.lock.json`; the `Task` `OnStartExecution` domain-guard correction required to make the existing `Task.tla` prove cleanly is allowed (with regenerated Go/TLA and TLC-updated lock). `bash scripts/verify-tla.sh` (no `--force`; `SOFA_TLC_RUNNER=java` where the pinned container image is unreachable) must pass as lock `SKIP`; `nibboundary` and `hookspurity` zero warnings; `SOFA_FULL_QUALITY=1 go run ./scripts/check-go-quality.go` passes.

## Success Criteria

- `go test -tags with_tla -race ./nib/session/... -run TestTurnGateRegression` passes.
- `go test -race -count=1 ./nib/session/... ./nib/harness/verify/...` passes.
- `go run ./cmd/nibboundary ./nib/...` and `go run ./cmd/hookspurity ./internal/... ./nib/...` pass.
- `bash scripts/verify-tla.sh` passes without `--force` and hits `SKIP` on unchanged models.
- `SOFA_FULL_QUALITY=1 go run ./scripts/check-go-quality.go` passes.
- Python `uv run pytest` suites (`nib/sdk/python`, `plugins/sofa-harness-claude`, `plugins/sofa-harness-agy`) and TypeScript `npm test` (`nib/sdk/typescript`) pass where toolchains are available.

## Out of Scope

- No unrelated changes to production actor specs, generated code, plugin implementations, or `proofs.lock.json`; only the Task `StartExecution` guard fix and its real-TLC proof are in scope.
- No v1 compatibility bridge resurrection (`[NIB003]` physical boundary stays locked).
- No git commit/push (host manages Git checkpoints).
