# Feature Specification: Slice 232 — `tlcrunner` extraction to `nib/`, `nib/turnrt`, and `hookspurity` scope

## Summary

Stage 14 slice 232 establishes the self-contained `nib` formal-toolchain base:

1. Move the pure-stdlib TLC executor and `proofs.lock.json` incremental fingerprint engine from `internal/tlcrunner` into `nib/tlcrunner`.
2. Keep `internal/tlcrunner` as a zero-behavior-drift thin alias/forwarder package for existing callers under `internal/` and `cmd/`.
3. Add `nib/turnrt`, a pure in-memory, zero-Dapr / zero-`StateManager` controlled runtime base built around `Machine[TCtrl, TDom]`, with:
   - a single `turnMu` serializing turns,
   - `Effects` cut points that unlock around slow external work and reload the snapshot on re-lock,
   - an asynchronous single-worker `WakeSelf` (`PublishWake`) queue so `WakeSelf` never blocks the caller's stack frame,
   - graceful idempotent `Close` that reaps the background wake worker,
   - zero-overhead trace by default and `-tags with_tla` NDJSON state-transition trace output.
4. Extend the `hookspurity` analyzer's `isTargetDomainPkg` predicate to cover `/nib/session/*/domain` and `/nib/harness/*/domain` in addition to existing actor domain paths, without relaxing HP001–HP005.

## Requirements

### R1 — `nib/tlcrunner` owns the pure implementation
- `nib/tlcrunner/runner.go` and `nib/tlcrunner/smart.go` contain the migrated implementation.
- `nib/tlcrunner` imports only the Go standard library (no `sofa/internal/...`, no `dapr/go-sdk`, no HCL/DAG packages).
- Migrated unit tests `nib/tlcrunner/fallback_test.go` and `nib/tlcrunner/smart_test.go` exercise the package through its public API.

### R2 — `internal/tlcrunner` compatibility forwarders
- Every exported constant, variable, type, method set, and function previously exposed by `internal/tlcrunner` remains available with identical signatures and behavior.
- Type aliases (`type X = nib.X`) preserve method sets and interface satisfaction; functions forward to `nib/tlcrunner`.
- Existing tests importing `internal/tlcrunner` and `cmd/sofa-spec-gen` continue to compile and pass unchanged.

### R3 — `cmd/sofa-spec-gen` imports `nib/tlcrunner`
- Production import in `cmd/sofa-spec-gen/main.go` switches to `github.com/lonegunmanb/sofa/nib/tlcrunner`.

### R4 — `nib/turnrt` controlled in-memory runtime
- `Machine[TCtrl, TDom]` holds Control/Domain snapshot state guarded by a single `turnMu`.
- `PublishWake(action)` enqueues onto an asynchronous single-worker goroutine and returns immediately; it never drains/runs the target action synchronously on the caller's stack.
- Actions execute through `Run(ctx, action)`. Action handlers receive a `Turn[TCtrl, TDom]` working snapshot.
- `Effects` cut points (`Cut` / generic `CutValue`) commit the working snapshot, unlock `turnMu`, execute the external callback outside the lock, re-lock, and refresh the working snapshot from the latest machine state so interleaved turns are visible.
- `Close()` is idempotent, stops accepting new wakes/runs, discards not-yet-started wakes, waits for any in-flight worker action, and reaps the worker goroutine.
- Tracing: `EmitTransitionTrace` is a no-op by default and writes NDJSON records (to `$SOFA_TLA_TRACE_FILE` in append mode, otherwise stderr) under `-tags with_tla`, serialized with a mutex.
- `nib/turnrt` imports only the Go standard library.

### R5 — `hookspurity` target scope
- `isTargetDomainPkg` recognizes package name `domain` whose path ends in `/domain` and contains `/internal/actor/`, `/nib/actor/`, `/nib/session/`, or `/nib/harness/`.
- Near misses (e.g. `/nib/sessionx/domain`, non-`domain` package name, `/domainish`) remain excluded.
- HP001–HP005 diagnostic text and rules remain unchanged.

## Constraints
- Obey all 12 Stage 14 iron rules; in particular `[NIB001]`/`[NIB002]` boundaries and async `WakeSelf`.
- Every added/modified production function must satisfy `funlen <= 80` and `gocognit <= 30` with zero unjustified `//nolint`.
- Do not break `internal/specgen` `//go:build formal` tests or `scripts/verify-tla.sh` incremental lock behavior.
- No git commit/push operations (host manages Git).

## Acceptance Criteria
1. `nib/turnrt/runtime_test.go` proves: action `A` calling `PublishWake("B")` returns in `<10ms` while `B`'s `Effects` is blocked on channel `ch`; closing `ch` lets `B` finish; `Close()` reaps the worker without leak. Also covers cut-point interleaving snapshot visibility and concurrent race-free execution.
2. `nib/turnrt` has negative/adversarial tests (unknown action, duplicate registration, closed machine, error rollback semantics, wake-after-close).
3. `bash scripts/verify-tla.sh` (no `--force`) and `go run ./cmd/hookspurity ./internal/... ./nib/...` are green.
4. `go run ./cmd/nibboundary ./nib/...` and `go run ./scripts/check-go-quality.go` are green.
5. Targeted `go test -race -count=1` and `golangci-lint run` pass for all changed packages, including `-tags with_tla` and formal-tag compilation checks.

## Out of Scope
- `runtime=memory` code generation in `nib/specgen` (slice 233).
- `TurnGate` domain/spec/verification (slices 235–239).
- Any protocol/SDK/plugin changes.
