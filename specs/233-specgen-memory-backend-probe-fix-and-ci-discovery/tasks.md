# Tasks: Slice 233

## 1. Spec artifacts
- [x] Write `spec.md`, `plan.md` (with `## Old-Path Parity Table`), and `tasks.md`.

## 2. Probe channel fix (TDD red → green)
- [x] Add failing test asserting a memory spec with numeric `SlotStep map[string]int` and no `*Nonce` produces no `probes` injection and does not zero the map.
- [x] Remove non-`*Nonce` numeric map fallback loop in `nib/specgen/gen_tla.go` `discoverProbeChannel`.
- [x] Verify existing actor TLA+ / `proofs.lock.json` drift zero.

## 3. `runtime=actor|memory` IR + parser
- [x] Add `Runtime` field and constants to `nib/specgen/ir.go`.
- [x] Parse `runtime` in `nib/specgen/parser.go` buildIR, default `actor`, reject unsupported values.
- [x] Add parser tests for default, memory, and invalid runtime rejection/backward compatibility.

## 4. `runtime=memory` Go backend
- [x] Add `turnrt` module import spec and `<snake>_machine.gen.go` filename helper.
- [x] Implement memory machine generation in `nib/specgen/gen_go.go`: `turnrt.Machine`, action handlers, guard errors, `Turn.Cut` effects, async `Turn.PublishWake` for `WakeSelf`, no Dapr imports.
- [x] Ensure `runtime=actor` generation remains byte-identical.
- [x] Add negative/adversarial tests: no Dapr import, no synchronous wake drain, guard error translation, numeric map not zeroed.

## 5. CLI discovery & module imports
- [x] Extend `discoverContracts` to scan `contracts/actors` and `nib/contracts/turngate`.
- [x] Add `turnrt` to `nibModuleImports`.
- [x] Extend `scanGeneratedPackages` with `nib/session/gen`.
- [x] Add tests for discovery of both roots and nib module import mapping.

## 6. Local & CI gate alignment
- [x] Update `scripts/verify-tla.sh` and `scripts/verify-tla.ps1` to aggregate both roots and run `go test -tags formal ./nib/specgen/...`.
- [x] Update `.github/workflows/formal-actor-specs.yml` paths, `hookspurity ./nib/...`, auto-discovery/full spec verify args, and `./nib/specgen/...` formal negative controls.

## 7. Verification & delivery
- [x] Run `go test -race ./nib/specgen/... ./cmd/sofa-spec-gen/...`.
- [x] Run `golangci-lint run ./nib/specgen/... ./cmd/sofa-spec-gen/...`.
- [x] Run `go run ./cmd/nibboundary ./nib/...` and `go run ./cmd/hookspurity ./nib/...`.
- [x] Run `bash scripts/verify-tla.sh` (no `--force`): all non-`Task` models match `proofs.lock.json` with zero drift; documented the pre-existing baseline `Task` artifact drift (`b1334738` added `OnStartExecution` to `contracts/actors/task_spec.go` without regenerating `Task.tla`/`proofs.lock.json`), leaving forbidden existing TLA/lock artifacts untouched.
- [x] Write `/.sofa/artifacts/summary.md` with `## Production Wiring` and `## Rerun & Compat Tests`.

## 8. QC Round 1 memory rework
- [x] Preserve action-scoped `SingleFlight` admission/coalescing across Effects `Turn.Cut` release; coalesced follow-up dispatched asynchronously via `PublishWake` without synchronous wake drain (`QC-001`).
- [x] Carry the active request for same-action `WakeSelf`; cross-action wakes needing an underivable request fail closed at generation time (`QC-002`).
- [x] Resolve `WakeSelf` targets using TLA `On`-prefix alias rules and emit the canonical registered method name; reject unmapped targets at generation time (`QC-003`).
- [x] Consume the prepared wake reason expression so hoisted locals compile in generated Go (`QC-004`).
- [x] Add compiler-backed/adversarial tests: concurrency coalescing behavior, same-action wake request propagation, alias canonicalization/rejection, local reason compilation (`TestGenerateGo_MemorySingleFlightWakeBehavior`, `TestGenerateGo_MemoryWakeAliasAndInvalidTarget`, `TestGenerateGo_MemoryWakeReasonLocalCompiles`).

## 9. QC Round 2 memory rework
- [x] Combine same-action `WakeSelf` and overlapping arrivals into one per-action pending wake flag and publish exactly one asynchronous follow-up after the active turn, preserving the active request (`QC-006`).
- [x] Clear SingleFlight admission and pending state via `defer` on normal/error/panic returns while preserving `turnrt` panic propagation and background recovery (`QC-007`).
- [x] Allow verified payload-free cross-action request DTOs (empty struct zero value, pointer-safe) and continue rejecting cross-action request DTOs with fields (`QC-008`).
- [x] Add regression tests: single-pending static assertions, background wake panic recovery then successful retry, payload-free cross-action wake behavior `["w1","w2"]`, and non-empty cross-action DTO rejection (`TestGenerateGo_MemoryBackend`, `TestGenerateGo_MemorySingleFlightWakeBehavior`, `TestGenerateGo_MemorySingleFlightRecoversAfterWakePanic`, `TestGenerateGo_MemoryCrossActionEmptyRequestWake`).

## 10. QC Round 3 memory rework
- [x] Verify the complete local Go struct field list (including embedded fields) in memory `emptyRequestExpr` via AST before accepting an empty request DTO; keep shared parser IR unchanged so legacy artifacts do not drift, and fail closed for embedded-only DTOs (`QC-009`).
- [x] Emit a non-nil zero allocation `new(T)` (resolved qualifier preserved) for verified empty pointer request DTOs instead of typed nil so destination nil guards accept cross-action wakes (`QC-010`).
- [x] Add red-first regressions: embedded-field `DrainRequest` rejection and pointer `*DrainRequest` non-nil guard wake executing `Acquire` ids `["w1","w2"]` (`TestGenerateGo_MemoryCrossActionEmptyRequestWake`, `TestGenerateGo_MemoryCrossActionEmptyPointerRequestWake`).
- [x] Synchronize generated wake regression tests with a FIFO barrier through `turnrt` wake queue before exact sequence/retry assertions (`QC-011`; `TestGenerateGo_MemorySingleFlightCoalescesAndCarriesWakeRequest`, `TestGenerateGo_MemorySingleFlightRecoversAfterWakePanic`).
