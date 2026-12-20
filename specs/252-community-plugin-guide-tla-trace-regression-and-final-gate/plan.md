# Implementation Plan: Stage 14 Slice 252

**Spec**: `specs/252-community-plugin-guide-tla-trace-regression-and-final-gate/spec.md`
**Slice Blueprint**: `docs/stage14/252-community-plugin-guide-tla-trace-regression-and-final-gate.md`

## Technical Context

- Language/Version: Go 1.27.3; Python 3 (uv/pytest) and TypeScript (npm/vitest) for plugin verification and SDK suites.
- Primary packages: `nib/session`, `nib/harness/verify`, `nib/contracts/turngate`, `nib/turnrt`, `nib/sdk/{go,python,typescript}`, `plugins/sofa-harness-{codex,claude,copilot,agy}`.
- Testing: `go test -tags with_tla -race ./nib/session/... -run TestTurnGateRegression`, `go test ./nib/harness/verify/...`; Python `uv run pytest`; TypeScript `npm test`.
- Constraints: `[NIB001]`/`[NIB002]`/`[NIB003]`; no `sofa/internal|cmd|tools|pkg` imports in `nib/**`; no external network downloads; `funlen <= 80`, `gocognit <= 30`; TLA proof lock incremental verification only (never `--force`).

## Investigation Summary

- `nib/turnrt/trace_tla.go` (`//go:build with_tla`) defines `EmitTransitionTrace(machineType, machineID, action, fields...)` writing NDJSON `{machine_type, machine_id, action, fields:{ctrl,domain}}` to `$SOFA_TLA_TRACE_FILE` or stderr. `nib/turnrt/trace_nop.go` no-ops without the tag.
- `nib/turnrt/runtime.go:275 traceSuccessLocked` emits `"ctrl", m.ctrl, "domain", m.dom` only after a committed transition.
- `nib/session/turn_gate_adapter.go:225` configures `TurnGateActor` with `MachineType: "TurnGate"`, `MachineID: "session-gate"`.
- `nib/contracts/turngate/turn_gate_spec.go:358` defines the five TLA safety invariants over `TurnGateCtrl`; `verification/tla/generated/TurnGate.cfg` lists `TypeOK`, five `Inv_*`, and three `Live_*` properties.
- `nib/session/gen/turngate/service.go` exposes actor RPCs `OnObservePre`, `OnObserveStreamStart`, `OnObserveStreamComplete`, `OnObservePost`, `OnObserveModelStep`, `OnTurnResult`, `OnAdmitHostTool`, `OnFlushHostBarrier`, `OnRunHostTool`.
- `debug.ReadBuildInfo().Settings` contains `-tags = with_tla` when built with `-tags with_tla`, allowing the single regression test file to require trace validation under the tagged gate while still running scenario assertions untagged.
- Existing regression patterns: `nib/session/issues92_94_gates_test.go`, `slice238_qc_regression_test.go`, `slice249_copilot_turngate_regression_test.go`, `slice249_copilot_v2_rewrite_test.go`, `slice250_agy_cross_channel_regression_test.go`.
- Verify API: `nib/harness/verify/verifier.go` defines `VerifyOptions{PluginPath, Args, WorkDir, Env, ProviderType, WireAPI, SkipLLMChaos, ...}` and `RunVerify(ctx, opts) (*VerifyResult, error)`. Plugin binaries are executed through `hashicorp/go-plugin`.
- Plugin layouts: Go modules `plugins/sofa-harness-{codex,copilot}` (main under `cmd/`, depending on `github.com/lonegunmanb/nib/sdk/go`); Python bundles `plugins/sofa-harness-{claude,agy}` built via `uv` + `scripts/build_linux_bundle.py` using `nib/sdk/python`; TypeScript echo plugin `nib/sdk/typescript/bin/nib-harness-echo` (+ `.cmd`, `.js`).
- Stale docs: `docs/harness-plugin-contract.md` documents v1; `nib/README.md` still claims neutral `pkg/harnessplugin`; `AGENTS.md` lacks Stage 14 index.

## Old-Path Parity Table

| Old/legacy behavior | New/required behavior | Production caller | Test asserting parity |
| --- | --- | --- | --- |
| `#92`: unregistered tool drift / subagent tool events leaking into main model-step gate | TurnGate adapter denies unregistered drift and keeps subagent observations isolated from the main handoff/completion accounting | `nib/session/gates.go:1298` (`PreToolUse`), `nib/session/gates.go:1665` (`PostToolUse`), `nib/session/turn_gate_adapter.go` | `TestTurnGateRegression_92ToolDriftAndSubagentLeak` (`nib/session/turn_gate_regression_test.go:73`) |
| `#93`: concurrent anonymous hooks out-of-order + `ModifiedArgumentsJson` stealing another slot | Dual fingerprint + channel-aware correlation binds original and rewritten args to one slot; out-of-order stream starts/completions settle independently | `nib/session/turn_gate_adapter.go:873` (`BindModifiedPreToolArguments`, `preCorrelationSlotsLocked`) | `TestTurnGateRegression_93ConcurrentAnonymousOutOfOrderAndModifiedArgsStealing` (`nib/session/turn_gate_regression_test.go:153`) |
| `#94`: dual-observer divergent order + read-only cache poisoning / double quota charge | Hook + Permission observations merge monotonically (`DENY` sticky), read-only escalation denied, quota charged at most once | `nib/session/gates.go:722` (`ObserveSessionEvent`), `nib/session/gates.go:1298`, `nib/session/gen/turngate` | `TestTurnGateRegression_94DualObserverOrderAndReadOnlyPoisoning` (`nib/session/turn_gate_regression_test.go:220`) |
| `#97`: approved tool breaks before stream start, host tool tailgates, 80% handoff stalls | Orphan slot reclaimed during host flush barrier; host execution gated on `Flushed`; handoff preempts once in-flight reaches zero (including the `HANDOFF_DRAINING` transition) | `nib/session/gates.go:1848` (`WrapHostTool`), `nib/session/turn_gate_adapter.go:1436` (`executeHostTool` → `OnAdmitHostTool`), `nib/session/gen/turngate` (`OnFlushHostBarrier`/`OnRunHostTool`) | `TestTurnGateRegression_97PrecheckBrokenChainCrossPipelineAndHandoff` (`nib/session/turn_gate_regression_test.go:274`) |
| Legacy per-plugin v1 integration verification only | Unified `nib/harness/verify` cross-language acceptance for all five plugins with offline guards | `nib/harness/verify/verifier.go:125` (`RunVerify`), `cmd/nib/harness_verify_cmd.go:20` (`newHarnessVerifyCommand`) | `TestAllPluginsVerify` + subtests `codex`/`claude`/`copilot`/`agy`/`nib-harness-echo` (`nib/harness/verify/all_plugins_verify_test.go:21`) |
| Task TLA model omitted `StartExecution`, hiding an unguarded accepted transition from terminal states | `OnStartExecution` mirrors the domain executable-status guard (`TerminalStatus == "none" && Status in {LAUNCHING, RUNNING}`); regenerated Go + `Task.tla` prove clean under TLC and `ControllerTask`/`TaskRegistryCluster` re-proved | `contracts/actors/task_spec.go:237` (`OnStartExecution`), `nib/actor/gen/task/task_actor.gen.go:274` (`TaskActor.StartExecution`), `verification/tla/generated/Task.tla:83` | `go test ./nib/actor/gen/task/... ./nib/actor/task/...` + real TLC proof `Task`/`ControllerTask`/`TaskRegistryCluster` in `verification/tla/generated/proofs.lock.json` |
| v1 contract doc / stale `pkg/harnessplugin` / missing Stage 14 index | `nib.harness.v2` guide, three iron laws, SDK templates, verify guide, Stage 14 indexes | Documentation truth | Doc review + `rg` check for stale v1/`pkg/harnessplugin` claims |

## Design Details

### `nib/session/turn_gate_regression_test.go`

- Package `session`, single file, `TestTurnGateRegression_*` names.
- Helper `turnGateRegressionWithTLA(t)` detects `-tags with_tla` via `debug.ReadBuildInfo().Settings`; sets `SOFA_TLA_TRACE_FILE` with `t.Setenv` to `filepath.Join(t.TempDir(), "turngate.ndjson")`.
- Each test builds a v2 `GateController` via `newTestGateController` (cleaning up `gates.turnGate.actor.Close()`), exercising the real `PreToolUse`, `PostToolUse`, `ObserveSessionEvent`, and `WrapHostTool` paths.
- `#92`: read-only controller + unregistered/drifted tool name must fail closed; subagent event with `SubagentID` does not park the main turn and is released cleanly.
- `#93`: two concurrent anonymous `PreToolUse` calls (Hook channel, empty ToolCallID), bind `ModifiedArgumentsJson` (A' / B'), then emit out-of-order stream starts/completions; assert both slots settle and no cross-slot argument stealing.
- `#94`: read-only role (`SessionRole: "qc"` / read-only exec mode), hook observation first (untagged) then permission observation escalating to write -> deny is monotonic; repeated observations never charge quota more than once; read-only cache not poisoned.
- `#97`: approve a tool at step 1, advance model step, leave it without stream start; invoke a host tool (checkpoint/handoff) with a `FlushHook`; assert orphan slot is reclaimed, host tool runs only after flush barrier, `ActiveToolCalls()` returns to 0, and handoff/checkpoint proceeds.
- Under `with_tla`: parse NDJSON trace (`machine_type == "TurnGate"`), require non-empty frames, decode `fields.ctrl` into generated `turngate.TurnGateCtrl` and verify every frame satisfies:
  - `TypeOK` structural bounds (valid host phase/decision/slot values, bounded pending tools/approved steps, initialized maps),
  - `Inv_NoReservationStealing` (`ActiveReservations <= 1`),
  - generalized `Inv_InFlightAccounting` (`InFlightNonHost` equals count of `Accounted` true entries; exact bounded predicate when keys are `call-par-a`/`call-par-b`),
  - `Inv_DualObserverMonotonicDeny` (`DenySeen => Decision == "DENY"`),
  - `Inv_AtMostOnceQuotaCharge` (`QuotaCharges <= 1`),
  - `Inv_HostToolCausalBarrier` (`HostExecuted => Flushed`).
- Assert no trace frames are dropped as invalid JSON; report frame index/action on failure.

### `nib/harness/verify/all_plugins_verify_test.go`

- Package `verify_test` (external black-box test; zero `sofa/internal` imports per `[NIB003]`).
- `TestAllPluginsVerify(t *testing.T)` with subtests `codex`, `claude`, `copilot`, `agy`, `nib-harness-echo`.
- Shared helpers locate repo root by walking up from the test working directory until `go.mod` with module `github.com/lonegunmanb/sofa` and `plugins/` exist.
- Go plugins (`codex`, `copilot`): build offline via `go run ./scripts/build-bundle.go -out <tmp> -os <goos> -arch <goarch> -codexsrc ./scripts/testdata/fakecodex` (or `-codexbin $SOFA_TEST_CODEX_BIN` for full chaos) with `GOPROXY=off`. Codex runs `RunVerify` with `ProviderType: "openai"`, `WireAPI: "responses"`, `SkipLLMChaos: true` for the scripted fake fixture; the sole static failure permitted to skip is the documented container `auth_mode=host` restriction (`CodeSessionOpenFailed` containing `host credential reuse requires sandbox.runtime = "host"`). Copilot requires `SOFA_TEST_COPILOT_BIN` and skips explicitly when unset because the fakecopilot fixture needs harness secrets and writes outside the sandbox.
- Python plugins (`claude`, `agy`): require `uv` on PATH (`exec.LookPath`) and run offline (`GOPROXY=off`, `GOSUMDB=off`, `UV_OFFLINE=1`) using `uv run --python 3.12 ./scripts/build_linux_bundle.py --out <tmp>/bundle --arch <runtime.GOARCH> --nib-sdk-wheel <wheel>`. Missing offline Python 3.12 interpreter/cached wheels skips explicitly with the command diagnostic (no network downloads).
- TypeScript echo: check `node` via `exec.LookPath`; skip explicitly if absent. Resolve `nib/sdk/typescript/bin/nib-harness-echo` (or `.cmd` on Windows), assert JS entry exists and Node can resolve `@grpc/grpc-js`, `@grpc/proto-loader`, `node-forge`, then run `RunVerify` with `ProviderType: "openai"` (passes once dependencies are installed).
- All subtests use `context.WithTimeout`, `t.TempDir()`, and descriptive error messages.

### Documentation

- `docs/harness-plugin-contract.md`: full rewrite for `nib.harness.v2`:
  - Overview of host vs plugin boundary, stateless forwarder model, `RunTurn` bidirectional stream, AutoMTLS.
  - Plain-language community "three iron laws" (no hidden plugin state/tool ledger/blacklist; no forged IDs/hardcoded `sofa` names; forward ordered events with empty ID when native ID absent, host owns verification).
  - Copy-paste ~50-line minimal templates for Go (`nib/sdk/go`, `github.com/lonegunmanb/nib/sdk/go/harnessv2`), Python (`nib-harness-sdk`), TypeScript (`nib/sdk/typescript`).
  - `nib harness verify` local guide (phases, chaos scenarios, exit codes, environment skip notes, offline build notes).
  - Independent-repo publishing standards (module/dependency boundaries, versioning, binary launchers `.cmd`, release naming/checksums, never depending on `sofa`).
- `nib/README.md`: register Stage 14 `232`–`252`, `[NIB003]` zero-internal dependency boundary, `TurnGate` formal spec/lock, `nib/sdk/{go,python,typescript}` truth; remove stale `pkg/harnessplugin` claim.
- `AGENTS.md`: add Stage 14 index in Sources of Truth (232–252, v2 protocol, three iron laws, TurnGate TLA lock), and `nib.harness.v2`/`[NIB003]` workspace rules in Tech Stack / conventions.

## Verification Strategy

1. `gofmt -w` on changed Go files; `go vet` changed packages.
2. `go test -race -count=1 ./nib/session/... ./nib/harness/verify/...`.
3. `go test -tags with_tla -race ./nib/session/... -run TestTurnGateRegression`.
4. `go run ./cmd/nibboundary ./nib/...` and `go run ./cmd/hookspurity ./internal/... ./nib/...`.
5. `bash scripts/verify-tla.sh` (default lock check, never `--force`). In this container Docker Hub is unreachable for the pinned `eclipse-temurin:21-jre-alpine` image, so the script-supported host launcher is used: `SOFA_TLC_RUNNER=java bash scripts/verify-tla.sh` (0 models verified / 10 skipped after the Task re-proof).
6. SDK/plugin suites: `uv run pytest` in `nib/sdk/python`; `uv run --extra dev pytest` in `plugins/sofa-harness-claude` and `plugins/sofa-harness-agy`; `npm ci && npm test` in `nib/sdk/typescript`.
7. `SOFA_FULL_QUALITY=1 go run ./scripts/check-go-quality.go`.
8. `git status` clean of unintended files (no commit/push).

### Final-Gate Drift Resolution

- Regenerating `Task.tla` exposed `StartExecution` accepting a transition from terminal `SUCCEEDED` (violating `Inv_TerminalZeroLease`) because `OnStartExecution` lacked the production domain guard. Added `TerminalStatus == "none" && (Status == "LAUNCHING" || Status == "RUNNING")` in `contracts/actors/task_spec.go`, regenerated `nib/actor/gen/task/task_actor.gen.go`, then ran `SOFA_TLC_RUNNER=java bash scripts/verify-tla.sh --update-lock`. Task, ControllerTask and TaskRegistryCluster were re-proved by real TLC; all 10 models now SKIP on default check-lock.
