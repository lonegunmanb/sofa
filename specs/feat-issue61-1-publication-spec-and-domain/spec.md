# Feature Specification — Issue #61 Slice 1: Publication Specification & Pure Domain

**Feature directory**: `specs/feat-issue61-1-publication-spec-and-domain/`
**Status**: Implemented
**Input**: Issue #61 “Dual-codegen Phase 2 worker publication & merge handoff specification, pure domain, and generated Go + TLA+”.

## 1. Summary

Define one model-driven actor specification for the worker → shared `work_branch`
publication handoff and its Merge/downstream release gate. The same
`contracts/actors/publication_spec.go` source generates:

- `internal/actor/gen/publication/*.gen.go` (Dapr-style actor + control state), and
- `verification/tla/generated/Publication.{tla,cfg}` (finite TLA+ model).

Both consume the hand-written pure domain under
`internal/actor/gen/publication/domain/`, so production decisions and the formal
model share one publication semantics. This slice is specification, domain,
generated code, and Tier 1 tests only; it does not wire the actor into the
server or change existing `MergeActor`/`NodeActor` behaviour.

## 2. User Stories

- **US-1 (P1)**: As a platform engineer, I need an adversarial publication model
  covering one node, two workers, two epochs, and one shared branch, so that
  launch timeouts, late old-epoch callbacks, duplicate/out-of-order delivery,
  ABA re-points, and control-plane restarts are decided by a state machine rather
  than by ad-hoc retries.
- **US-2 (P1)**: As a reviewer, I need the generated Go actor and the TLA+ model
  to share one pure domain, so a passing model is evidence about production
  behaviour rather than a parallel re-implementation.
- **US-3 (P1)**: As an operator, I need Merge and downstream release to happen
  only after publication is confirmed, and to carry the exact confirmed version,
  so downstream work can never observe an unconfirmed or stale branch tip.

## 3. Functional Requirements

- **FR-001 Model bounds**: exactly `Nodes = {n1}`, `Workers = {w1,w2}`,
  `Epochs = 0..2`, `Versions = {v0,v1,v2}`, `Ops = {o1,o2}`,
  `Leases = {l1,l2}`, and `RemoteGeneration = 0..3`.
- **FR-002 Candidate admission**: bind `v1` to epoch 1 / worker `w1` / lease `l1`
  and `v2` to epoch 2 / worker `w2` / lease `l2`; reject a lower epoch and any
  new candidate while reconciliation is owed.
- **FR-003 Durable operation record**: before any Git write, persist
  `{OpID, Epoch, TargetVersion, ExpectedOldVersion, ExpectedGeneration}` in the
  single actor envelope.
- **FR-004 Three separable transitions**: model (1) `IssuePush`, (2)
  `RemoteUpdate` with op/epoch/lease identity checks plus a CAS on both the
  expected tip and expected generation, and (3) `ReceiveAck` confirmation.
- **FR-005 Unknown outcome reconciliation**: a timed-out push, conflicting update,
  ABA re-point, or restart sets `NeedReconcile`; no next publish on the same
  branch may be authorized until `ObserveRemote` + `Reconcile` resolves the
  outcome as landed or absent.
- **FR-006 ABA / version reuse**: an external re-point back to a previously
  published version increments the remote generation; a stale operation that
  expected the old generation must fail even when the old version is again the
  branch tip.
- **FR-007 Late / duplicate / out-of-order callbacks**: late old-epoch reports and
  pushes, duplicate remote updates, old-epoch acknowledgements, and duplicate
  release watchdogs must be rejected or treated idempotently without moving the
  branch or emitting twice.
- **FR-008 Restart**: a control-plane restart during `AUTHORIZED`/`ISSUED`
  preserves the durable operation and converts the in-memory turn to `UNKNOWN`;
  the restarted actor reconciles before writing again.
- **FR-009 Release gate**: emit `PUBLICATION_TO_MERGE` and
  `PUBLICATION_TO_DOWNSTREAM` exactly once, only from `CONFIRMED`, with
  `CorrelationID == ConfirmedVersion`.
- **FR-010 Outbox settle semantics**: both publication handoff boundaries have
  accepted/duplicate/stale settle rows and retryable-error rows in
  `internal/protocol`, so a delivered release row is actually cleared from the
  durable outbox.
- **FR-011 Purity**: the domain package performs no I/O, has no clock/transport
  coupling, and passes `go run ./cmd/hookspurity ./internal/actor/...`.
- **FR-012 Documentation**: scale bounds, allowed faults, and fairness/progress
  assumptions are documented in `contracts/actors/publication_spec.go` itself.

## 4. Safety Invariants

- **Inv-1 Stale write isolation**: whenever the phase is `REMOTE`, the remote tip
  and generation match the accepted operation's target and `ExpectedGeneration+1`.
- **Inv-2 Confirmed version matches the shared branch tip** while the remote is
  stable.
- **Inv-3 No release before confirmation**: a Merge/downstream release implies a
  non-`none` confirmed version and `ReleaseVersion == ConfirmedVersion`.
- **Inv-4 No duplicate release**: each release transition count is at most one.
- **Inv-5 Unknown requires reconciliation**: `UNKNOWN` and `NeedReconcile` are
  coupled, and no new publish may advance from an unknown outcome.
- **Inv-6 Candidate epoch binding**: `v1` always implies epoch 1/`w1`/`l1`; `v2`
  always implies epoch 2/`w2`/`l2`.
- **Inv-7 Operation persisted before write**: write-capable phases always carry a
  complete operation record.

## 5. Liveness Properties

- **Live-1 Reconcile progress**: an unknown outcome is eventually cleared when the
  remote is readable; the claim also accepts the remote becoming unreadable
  because `ObserveRemote` is an unfair external event.
- **Live-2 Confirmation progress**: a remote update is eventually confirmed by the
  ack watchdog; an external re-point may instead force reconciliation.
- **Live-3 Release progress**: a confirmed publication eventually releases Merge
  and downstream exactly once with the confirmed version; a newer authorized
  publish or external re-point may change the phase first.

## 6. Scale, Faults, and Fairness Assumptions

- The model is finite and exhaustive: one node, two workers/epochs/leases, three
  versions, two operations, and four remote generations.
- Allowed unfair environment events: `RemoteUpdate`, `ObserveRemote`,
  `RemoteRepoint`, and `Restart` may be delayed indefinitely; safety must hold for
  every interleaving.
- Weak fairness is assumed only for actor-controlled transitions: `IssuePush`,
  `Reconcile`, `ReceiveAck`, `ReleaseMerge`, and `ReleaseDownstream`.
- Liveness therefore requires the durable reminder/remote conditions named in
  each property; it never assumes that an external Git/worker event will occur.

## 7. Non-Goals

- No server/CLI/UI wiring of `PublicationActor`.
- No changes to existing `MergeActor`, `NodeActor`, or Stage 7 Track A IM types.
- No containerized `--verify` TLC run in this slice; the host runs TLC before
  final merge.

## 8. Verification

- `go run ./cmd/hookspurity ./internal/actor/...` — passes.
- `go run ./cmd/sofa-spec-gen --spec contracts/actors/publication_spec.go --check`
  — passes (12 actions, 25 control fields, 10 domain methods, 1 effects method).
- `go test ./internal/actor/gen/publication/... -count=1` — passes.
- `go run ./scripts/check-go-quality.go` — passes.
