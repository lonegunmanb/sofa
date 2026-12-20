# Implementation Plan: Slice 233

## Approach

1. **Spec-first**: author `spec.md`, this `plan.md` with the parity table below, and `tasks.md` before production edits.
2. **Probe fix**: delete the non-`*Nonce` numeric `map` fallback loop in `nib/specgen/gen_tla.go` `discoverProbeChannel()`. Keep explicit suffix matching and paired status discovery unchanged. Verify existing generated TLA+ / `proofs.lock.json` drift zero.
3. **Runtime directive**:
   - Add `Runtime` to `ActorSpecIR` with constants `RuntimeActor = "actor"` and `RuntimeMemory = "memory"`.
   - Parse `runtime` in `buildIR` from `//sofa:actor`; default to `actor`; reject unknown values with a positioned parse error.
4. **Memory codegen**:
   - Add `turnrt` module import spec and helper filename `<snake>_machine.gen.go` (strip `Machine`/`Actor` suffix).
   - When `ir.Runtime == RuntimeMemory`, emit `domain_iface.gen.go` and a memory machine file (no Dapr imports) backed by `nib/turnrt.Machine[Ctrl, Domain]`, with generated action methods, guard/effects cut points, and asynchronous `WakeSelf` via `Turn.PublishWake`.
   - Keep `runtime=actor` rendering byte-for-byte unchanged.
5. **CLI discovery**:
   - `discoverContracts` scans `contracts/actors` and `nib/contracts/turngate` for `*_spec.go` / `*_compose.go`.
   - `nibModuleImports` maps `turnrt` to `github.com/lonegunmanb/sofa/nib/turnrt`.
   - `scanGeneratedPackages` also scans `nib/session/gen`.
6. **Scripts & workflow**:
   - `scripts/verify-tla.sh`/`.ps1` aggregate both spec roots and run `go test -tags formal ./nib/specgen/...` alongside existing formal tests.
   - `.github/workflows/formal-actor-specs.yml` adds trigger paths for `nib/contracts/**`, `nib/turnrt/**`, `nib/session/**`, widens `hookspurity` to `./nib/...`, uses auto-discovery `--verify`, and adds `./nib/specgen/...` formal tests.
7. **Verification**: targeted red-first tests, race tests, golangci-lint, nibboundary, verify-tla incremental skip, hookspurity.

## Old-Path Parity Table

| Old surface / behavior | Change in slice 233 | Compatibility requirement | Production caller / test coverage |
| --- | --- | --- | --- |
| `discoverProbeChannel` fallback to first numeric map | Removed; only `*Nonce` suffix matches | Existing actor TLA+ and `proofs.lock.json` byte-identical | `nib/specgen` tests; `verify-tla.sh` lock check |
| `//sofa:actor` without `runtime=` | Defaults to `runtime=actor` | Existing specs parse and generate identically | `cmd/sofa-spec-gen` on `contracts/actors/*_spec.go`; existing specgen tests |
| `//sofa:actor constructor=manual` etc. | Unchanged; unknown `constructor` still rejected | Existing parse errors preserved | `nib/specgen` parser tests |
| `GenerateGo` output for actor specs | Unchanged; `runtime=actor` path same filenames/bytes | Existing generated `*_actor.gen.go` untouched | `nib/specgen` tests; `proofs.lock.json` |
| `GenerateGo` module import qualifiers (`actor`, `actorrt`, `protocol`) | Added `turnrt` qualifier with `ModuleImports` override | Existing overrides still work | `cmd/sofa-spec-gen` `nibModuleImports`; gen tests |
| `cmd/sofa-spec-gen --verify` discovery roots | `contracts/actors` plus `nib/contracts/turngate` (missing dirs skipped) | Existing specs still discovered; `--spec`/`--compose` explicit flags unchanged | `cmd/sofa-spec-gen` tests; `verify-tla.sh` |
| `scanGeneratedPackages` roots | Adds `nib/session/gen` alongside existing roots | Existing package discovery/drift checks unchanged | `cmd/sofa-spec-gen` generated drift tests |
| `scripts/verify-tla.sh` / `.ps1` formal tests | Adds `nib/specgen/...`; aggregates both roots | Incremental `proofs.lock.json` skip preserved; `--force` still opt-in | `bash scripts/verify-tla.sh` |
| `.github/workflows/formal-actor-specs.yml` paths & gates | Adds nib contract/turnrt/session paths, `hookspurity ./nib/...`, nib formal tests | Existing actor paths/negative controls retained | workflow review + local command parity |

## QC Round 1 Memory Rework

- **QC-001 SingleFlight**: generated memory structs carry `sfMu`, `sfActive_<Method>`, and `sfWake_<Method>`. The action handler marks active admission before `run<Method>` and resets it after, coalescing overlapping callers to a zero/accepted response while Effects `Turn.Cut` is in flight. Coalesced wake intent is dispatched asynchronously with `a.rt.PublishWake` after turn completion; no synchronous drain loop is emitted.
- **QC-002 wake request**: same-action `WakeSelf` emits `PublishWake(canonicalMethod, req)` using the active request. A cross-action wake whose target requires a request type cannot derive it safely and fails closed at generation time with a positioned diagnostic.
- **QC-003 wake alias**: `memoryWakeTarget` mirrors TLA `wakeSelfStage`: only `action.SingleFlight` targets where `strings.TrimPrefix(action.Method, "On") == target || action.Method == target` resolve; the canonical `action.Method` is emitted, and unmapped/non-literal targets fail generation.
- **QC-004 wake reason**: the reason expression is still prepared via `prepareExpr` and then consumed with `_ = <expr>`, so spec-local variables such as `reason := "acquired"` compile.
- **Verification**: `TestGenerateGo_MemorySingleFlightWakeBehavior` compiles and runs the generated package with a blocking Effects call (peak concurrent `Acquire == 1`, follow-up receives `w1`); `TestGenerateGo_MemoryWakeAliasAndInvalidTarget` validates `On`-prefix canonicalization and fail-closed invalid targets; `TestGenerateGo_MemoryWakeReasonLocalCompiles` compiles a generated package with a local reason.

## QC Round 2 Memory Rework

- **QC-006 duplicate follow-up**: same-action `WakeSelf` now sets the same per-action `sfWake_<Method>` pending flag under `sfMu` as overlapping arrivals. The SingleFlight wrapper reads and clears that flag once after the active turn and publishes exactly one asynchronous `a.rt.PublishWake` follow-up carrying the active request; no direct `turn.PublishWake` is emitted for same-action wakes.
- **QC-007 panic-safe admission cleanup**: the SingleFlight wrapper registers a `defer` immediately after setting `sfActive_<Method>`, clearing both admission and pending flags on normal, error, and panic unwinding. This preserves `turnrt` panic propagation and background wake recovery while preventing permanent coalescing after a recovered panic.
- **QC-008 payload-free cross-action wake**: cross-action `WakeSelf` may zero-construct a request DTO only when `emptyRequestExpr` verifies it as a truly field-free struct (local AST/IR declaration or qualified imported empty struct, with pointer-safe `(*T)(nil)` form). Request DTOs with fields still fail closed at generation time.
- **Verification**: `TestGenerateGo_MemoryBackend` asserts one `PublishWake` call and no `turn.PublishWake` for same-action wakes and presence of the shared `sfWake_Advance` flag; `TestGenerateGo_MemorySingleFlightWakeBehavior` covers overlapping callers plus `WakeSelf`; `TestGenerateGo_MemorySingleFlightRecoversAfterWakePanic` reproduces a background-wake Effects panic and asserts the next ordinary turn executes; `TestGenerateGo_MemoryCrossActionEmptyRequestWake` compiles/runs a `DrainRequest struct{}` cross-action wake (`["w1","w2"]`) and rejects a field-bearing `DrainRequest`.

## QC Round 3 Memory Rework

- **QC-009 complete struct shape**: `emptyRequestExpr` now prefers the authoritative local AST declaration (`parsed.findTypeSpec`) and requires the full `*ast.StructType` field list (including embedded fields) to be empty; the shared `ir.Structs` fallback remains only for qualified imported empty structs (`collectQualifiedStructs` uses `NumFields`). An embedded-only `type DrainRequest struct{ WorkerKey }` therefore fails closed at generation with `cannot derive request DrainRequest`; shared parser IR stays untouched so legacy artifacts cannot drift.
- **QC-010 non-nil pointer empty DTO**: for a verified empty pointer request DTO (`req=*DrainRequest`), `emptyRequestExpr` now emits `new(DrainRequest)` (resolved qualifier preserved via base type) instead of typed nil `(*DrainRequest)(nil)`, so destination guards such as `s.Require(req != nil)` accept cross-action wakes and their Effects execute.
- **QC-011 deterministic wake synchronization**: generated behavior tests queue a FIFO barrier action through `actor.rt.PublishWake` after the active turn returns, wait for it, then assert exact Acquire sequence (`len(ids)==2`, `calls==3` after retry) rather than permissive `>=` bounds or racing the panic unwind. The panic retry only starts after the barrier confirms the prior wake's recovery and deferred cleanup completed.
- **Verification**: `TestGenerateGo_MemoryCrossActionEmptyRequestWake` additionally rejects an embedded-field `DrainRequest`; `TestGenerateGo_MemoryCrossActionEmptyPointerRequestWake` compiles/runs a `*DrainRequest` cross-action wake with a non-nil guard and asserts `Acquire` ids `["w1","w2"]`; `TestGenerateGo_MemorySingleFlightCoalescesAndCarriesWakeRequest` and `TestGenerateGo_MemorySingleFlightRecoversAfterWakePanic` use the FIFO barrier for exact counts.

## Risks & Mitigations

- **Generated actor byte drift**: guard memory path strictly behind `ir.Runtime == RuntimeMemory`; run `scripts/verify-tla.sh` without `--force` and expect lock diffs from `--check-lock`.
- **Memory machine deadlock**: generate async `Turn.PublishWake`, never synchronous drain in action call stack.
- **Unused imports**: rely on existing content-scanned `goImportBlock` so memory output contains no Dapr import.
- **Complexity limits**: keep new rendering helpers small (`funlen <= 80`, `gocognit <= 30`).
