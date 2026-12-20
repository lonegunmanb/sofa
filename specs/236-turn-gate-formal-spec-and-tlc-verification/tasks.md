# Tasks: Stage 14 Slice 236

## Spec-First
- [x] T001 Write `spec.md`, `plan.md` (with Old-Path Parity Table), and `tasks.md`.

## Specification & Generation
- [x] T002 Author `nib/contracts/turngate/turn_gate_spec.go` with model sets/bounds, ctrl, DTOs, nine actions, dual SingleFlight host pipeline, five properties.
- [x] T003 Run `go run ./cmd/sofa-spec-gen --spec nib/contracts/turngate/turn_gate_spec.go --go-out nib/session/gen/turngate` to regenerate `domain_iface.gen.go` and `turn_gate_machine.gen.go` (no hand-edits).

## Service Wiring
- [x] T004 Implement `nib/session/gen/turngate/service.go` wiring slice 235 `domain` pure functions to generated `TurnGateDomainLogic`.

## Tests (TDD / Adversarial)
- [x] T005 Write `nib/session/gen/turngate/machine_test.go`:
  - concurrent `OnAdmitHostTool` (`call-par-a`,`call-par-b`) no drop, ordered execution;
  - `OnObservePre`/`OnObservePost` return promptly while `eff.Flush()` blocked;
  - four-condition orphan reclaim after FlushAck;
  - negative/rejection: non-zero in-flight real tool rejects head with `"other tool calls are still in flight"`; strict Deny monotonic flip; quota rollback at-most-once; idempotent duplicate observation; backward-compatible response fields;
  - QC-001 duplicate `OnObservePost` for `call-par-a` with `call-par-b` in flight preserves `InFlightNonHost==1` and rejects drain-required host execution;
  - QC-002 read-only WRITE ALLOW request returns DENY, and ALLOW-to-DENY escalation releases `ActiveReservations`/`QuotaCharges` exactly once (duplicate DENY idempotent).
  - QC-003 `OnTurnResult` rejects non-empty `PendingHostTools` with `actorrt.ErrGuardRejected`, preserving the queued host execution; succeeds after drain.
- [x] T006 Write `nib/specgen/formal_turn_gate_test.go` (`//go:build formal`) negative-control mutations (skip Flush, cross-argument reservation stealing, double quota charge, suppressed handoff preemption, suppressed orphan slot reclamation) assert TLC counterexample via `nib/tlcrunner`.

## TLA Proof & Lock
- [x] T007 Run `bash scripts/verify-tla.sh --update-lock` (no `--force`) to generate `verification/tla/generated/TurnGate.{tla,cfg}` and incrementally update `proofs.lock.json`.
- [x] T008 Run `bash scripts/verify-tla.sh` and assert TurnGate SKIP + drift rejection when spec modified without lock update.

## Verification & Delivery
- [x] T009 Run `go test -race -count=1 ./nib/session/gen/turngate/... ./nib/specgen/...`, `go test -tags formal ./nib/specgen/... -run TestFormalTurnGate -count=1`, `golangci-lint run ./nib/session/gen/turngate/... ./nib/specgen/...`, `go run ./cmd/hookspurity ./nib/...`, `go run ./cmd/nibboundary ./nib/...`, `go run ./scripts/check-go-quality.go`.
- [x] T010 Write `/.sofa/artifacts/summary.md` with `## Production Wiring` and `## Rerun & Compat Tests`; tick all tasks `[x]`.
