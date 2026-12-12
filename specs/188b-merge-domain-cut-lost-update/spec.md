# Feature Specification — Slice 188b: Keep Effect-Driven Domain Decisions Under the Turn Lock

## Summary

`sofa-spec-gen` lowered every mutation `Domain` call as a cut point: for an action with at
least one `Effects` call it emitted `emitCut()` (save + unlock) *before* cloning the domain,
ran the pure decision with the lock released, then re-locked, reloaded the envelope and
assigned `nextDom = sfDomN`. The assigned value is a whole-value domain snapshot taken
before the cut, so any domain write a concurrent turn committed in that window was silently
overwritten.

This slice completes the invariant `specs/129c-gen-merge-actor-cutover-and-lease-leak-fix`
D10 states ("the domain is a whole-value result, so a pre-cut clone plus a post-cut replace
drops any domain write a concurrent turn made in the window"): a mutation `Domain` decision
is pure in-process computation and always runs while the turn lock is held. `Effects` calls
still cut around their own boundary; only the domain decision stops cutting.

## Motivation (gate failure)

`go_quality` failed on
`internal/actor/gen/merge.TestGeneratedMergeActor_SerialDispatchAndDeduplication`
("`[]` should have 2 item(s), but has 0", "dedup must not add a fourth ticket"). The test
enqueues three candidates concurrently while the capacity-1 dispatch loop claims the head.
`TryDispatch`'s post-effect `CommitClaimed` rewrote the domain with its pre-cut clone,
dropping the two `AdmitTicket` writes; the orphaned queue ids were then dropped by the
`PrepFault` branch (`SeqTail` on a ticket the domain no longer held), so the tickets vanished
with no history row and no notice.

The failure is load-sensitive (reproduced at ~1 in 6 iterations under 16 busy loops; 30
serial runs are green), which is why it surfaced only inside the full `-p 1` gate.

## Requirements

- **FR-001** `renderDomainMutation` never releases `a.turnMu` around `actorrt.CloneDomain` or
  `a.logic.<Method>`; the error paths unlock before returning, as they already did for
  zero-cut actions.
- **FR-002** `Effects`, `WakeSelf`, `ScheduleReminder`/`CancelReminder` and multi-result
  effect hoisting keep their existing cut/reload lowering; only domain mutations change.
- **FR-003** Regenerated `internal/actor/gen/merge/merge_actor.gen.go` preserves every
  decision, guard, ctrl write, outbox row, and response; `nib/actor/gen/registry` and
  `internal/actor/gen/publication` regenerate byte-identically (no Effects-driven domain
  mutation exists in those specs).
- **FR-004** A deterministic structural regression test pins the invariant against the real
  `contracts/actors/merge_spec.go`: the `TryDispatch` turn may not clone the domain while the
  lock is released.
- **FR-005** No change to `web/**`, HCL, `.sofaplan`, REST/WS/MCP/CLI JSON, actor type names,
  wire error codes, persisted state fields or the TLA+ models.

## Governance note

`specs/129c` D10 fixed the zero-cut half of this hazard and recorded this test as the
reproduction; `specs/fix-issue49-tla-state-space-and-tlc` and
`specs/181-nib-harness-runtime-and-tool-runtime` then recorded the residual flake as
pre-existing and out of scope. The `go_quality` gate cannot be green with a ~1/6 failure
under load, and weakening the regression test would hide a documented ticket-loss defect, so
this slice completes D10's invariant instead of suppressing the signal. The alternative
(test-only serialisation of the fan-in) was rejected because Dapr-serialised turns are
already covered by the other merge tests and the concurrent fan-in is the only reproduction
of the defect.

## Acceptance Scenarios

1. The merge test passes 8000+ iterations under 16-way CPU saturation.
2. `go test ./internal/actor/gen/merge/... ./internal/actor/gen/publication/...
   ./nib/actor/gen/registry/... ./internal/specgen/... -count=1` is green.
3. `TestGenGo_Slice188bEffectDrivenDomainDecisionStaysLocked` fails against the pre-fix
   emitter and passes after it.
4. `go run ./scripts/check-go-quality.go` exits 0.
