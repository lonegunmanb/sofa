# Tasks: Stage 14 Slice 252 — Community Plugin Guide, `with_tla` Trace Regression, and Five-Plugin Final Gate

**Plan**: `specs/252-community-plugin-guide-tla-trace-regression-and-final-gate/plan.md`
**Spec**: `specs/252-community-plugin-guide-tla-trace-regression-and-final-gate/spec.md`

## TDD Ordering (Red → Green → Refactor)

### Phase 1 — Spec-first artifacts

- [x] T001 Create `specs/252-.../spec.md` describing the three objectives, contracts, requirements, and success criteria.
- [x] T002 Create `specs/252-.../plan.md` with investigation summary, Old-Path Parity Table, design details, and verification strategy.
- [x] T003 Create `specs/252-.../tasks.md` with TDD-ordered tasks and adversarial matrix.

### Phase 2 — TurnGate four-fault regression + `-tags with_tla` trace validation (Red first)

- [x] T004 Write failing characterization tests in `nib/session/turn_gate_regression_test.go`:
  - `TestTurnGateRegression_92ToolDriftAndSubagentLeak`
  - `TestTurnGateRegression_93ConcurrentAnonymousOutOfOrderAndModifiedArgsStealing`
  - `TestTurnGateRegression_94DualObserverOrderAndReadOnlyPoisoning`
  - `TestTurnGateRegression_97PrecheckBrokenChainCrossPipelineAndHandoff`
  Run `go test -tags with_tla -race ./nib/session/... -run TestTurnGateRegression` and confirm failures are due to missing regression coverage/assertions.
- [x] T005 Implement shared helpers (`turnGateRegressionWithTLA`, NDJSON frame parser, invariant checker) and refine scenarios until all pass with `-tags with_tla` and without the tag.
- [x] T006 Adversarial checks: empty/partial trace file fails under `with_tla`; out-of-order/duplicate observations; stale/duplicate completion; nil hooks; cross-slot argument collision; quota charge bound; host-tool barrier ordering; handoff orphan reclaim. Run with `-race`.

### Phase 3 — Five-plugin unified verify test (Red first)

- [x] T007 Write `nib/harness/verify/all_plugins_verify_test.go` with `TestAllPluginsVerify` subtests for `codex`, `claude`, `copilot`, `agy`, `nib-harness-echo`; add explicit environment probes (`go`, `uv`, `node`, bundle/bin presence) with `t.Skipf` diagnostics and offline flags (`GOPROXY=off`, `UV_OFFLINE=1`), zero `[NIB003]` violations.
- [x] T008 Run `go test ./nib/harness/verify/... -v -count=1`; confirm subtests either pass or skip with explicit reason; fix build/args/launcher paths for available toolchains.
- [x] T009 Adversarial checks: missing binary path fails/skips explicitly; offline guard prevents network downloads; Windows wrapper presence; `[NIB003]` import scan.

### Phase 4 — Documentation upgrade

- [x] T010 Rewrite `docs/harness-plugin-contract.md` for `nib.harness.v2`: plain-language three iron laws, Go/Python/TypeScript minimal templates using `nib/sdk/*` / `nib-harness-sdk`, `nib harness verify` guide, independent-repo publishing standards; remove v1 stale claims.
- [x] T011 Update `nib/README.md`: Stage 14 (`232`–`252`) registration, `[NIB003]` boundary, `TurnGate` formal lock, `nib/sdk/*` truth, remove stale `pkg/harnessplugin` mention.
- [x] T012 Update `AGENTS.md`: Stage 14 blueprint index, `nib.harness.v2`, `[NIB003]` workspace rules, TurnGate formal lock.

### Phase 5 — Final gates and artifacts

- [x] T013 Run `gofmt` on changed Go files and `go vet` changed packages.
- [x] T014 Run `go test -race -count=1 ./nib/session/... ./nib/harness/verify/...` and `go test -tags with_tla -race ./nib/session/... -run TestTurnGateRegression`.
- [x] T015 Run `go run ./cmd/nibboundary ./nib/...` and `go run ./cmd/hookspurity ./internal/... ./nib/...`.
- [x] T016 Run `SOFA_TLC_RUNNER=java bash scripts/verify-tla.sh` (no `--force`; expect lock SKIP) after resolving `Task` guard drift with a real TLC re-proof and updating `verification/tla/generated/proofs.lock.json`.
- [x] T017 Run Python/TS SDK suites (`uv run pytest` in `nib/sdk/python`; `uv run --extra dev pytest` in `plugins/sofa-harness-claude`, `plugins/sofa-harness-agy`; `npm ci && npm test` in `nib/sdk/typescript`).
- [x] T018 Run `SOFA_FULL_QUALITY=1 go run ./scripts/check-go-quality.go`.
- [x] T019 Write `/.sofa/artifacts/summary.md` with mandatory `## Production Wiring` (exact `file:line` callers) and `## Rerun & Compat Tests` (exact `TestXxx` names); call `sofa_complete_work`.

## Adversarial Test Matrix (5 Axes)

| Axis | Cases to cover |
| --- | --- |
| **1. Config overlap & precedence** | Unknown/drifted tool name in read-only manifest; host tool without explicit barrier policy defaults fail-closed; hook vs permission observations merged without overwriting deny; `ModifiedArgumentsJson` original vs rewritten fingerprint overlap. |
| **2. Fail-closed misses & nil seams** | Unregistered tool denied in read-only; missing trace file/tags fails under `with_tla`; plugin path missing/toolchain absent produces explicit skip/failure, never silent pass; nil `FlushHook` behavior covered via test default. |
| **3. Stale/out-of-order/cross-epoch replay** | Concurrent anonymous hooks with empty IDs; out-of-order stream start/complete; duplicate post/complete; stale approved step orphan reclaimed only at flush barrier; repeated observations charge quota at most once. |
| **4. Encoding/bounds/redaction extremes** | Trace NDJSON malformed/empty/partial frames; bounded TLA sets (`MaxModelStepSeq`, `MaxPendingHostTools`, `MaxSlots`, `MaxApprovedSteps`, `MaxActiveReservations`, `MaxQuotaCharges`, `MaxInFlightNonHost`); commands/args JSON normalization and cross-channel alias; Windows `.cmd` wrapper presence. |
| **5. Backward compatibility & sibling isolation** | Tests pass both with and without `-tags with_tla` for scenario assertions; generated Go/TLA artifacts and `proofs.lock.json` are zero-drift (Task `StartExecution` guard corrected and re-proved by TLC); `[NIB003]` zero `sofa/internal\|cmd\|tools\|pkg` imports; other plugins/harnesses untouched; docs retain protocol compatibility notes. |
