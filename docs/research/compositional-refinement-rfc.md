# Compositional Refinement RFC: Control-Owned Hard Gates and Property-Based Refinement Proofs

**Status:** Proposed for Issue #174  
**Repository:** `github.com/lonegunmanb/sofa`  
**Scope:** `ProcessRegistryActor`, `TaskActor`, `WorkerState`, with a compatibility assessment for `MergeActor` and `PublicationActor`  
**Date:** 2026-12-26

## Executive Summary

sofa deliberately splits each model-driven actor into a finite, TLC-checkable `Ctrl` projection and a rich Go `Domain` record. The bridge is `actorspec.Eval`: a spec action evaluates a pure domain call, switches on its finite outcome or typed projection, and maps that result into `Ctrl`. This keeps TLC tractable, but it leaves an unproved composition boundary between control and domain.

Issue #174 identifies three concrete consequences of that boundary:

1. **Control authority leaks into mutable domain data.** `ProcessRecord.Taints []string` in `nib/actor/registry/types.go` contains the reserved lifecycle marker `TaintShuttingDown = "nib.system/shutting-down"`. The scheduler, update validation, and archive logic therefore read and write a control-plane fact through a user-mutable collection whose ordinary entries are bounded by `model.MaxTaintsPerEntity` (64 entries), while `normalizeTaintRequest` reinserts the protected marker after that normalization (`nib/actor/registry/domain/logic.go`).
2. **Refinement is assumed rather than checked.** `contracts/actors/registry_spec.go`, `contracts/actors/task_spec.go`, and `nib/contracts/workerstate/worker_state_spec.go` describe when a domain verdict may update `Ctrl`, but production domain functions are checked mostly by example tests and bespoke parity helpers. Those parity helpers are partial: `RegistryLogic.VerifyDomainParity` checks drain and owner-generation parity, `TaskLogic.VerifyDomainParity` checks only human-decision parity, and `WorkerStateLogic` does not implement the generated parity hook.
3. **Some TLA+ invariants can be self-blinding and current negative controls are not uniform.** The real generated `ReportProbeResults` action clears `worker_shutting_down` while setting `idle_shutdown_retired` in the same next-state expression (`verification/tla/generated/ProcessRegistry.tla`). A guard mutant that only weakens the guard can therefore erase the very flag an invariant observes. Existing controls mix synthetic actions (`injectShutdownMutation` in `nib/specgen/formal_registry_shutdown_test.go`) and regex/string replacement of generated TLA text (`stage16MutateWorkerAction`, `taskWorkerRemoveDrainGuard`, `issue155ReplaceInAction`).

**Recommendation: Adopt all three pillars, in a bounded order.**

- **Pillar 1 (control-owned authority and generated hard gates):** Adopt first for `ProcessRegistryActor` shutdown/taint authority and `WorkerState` `Draining`/identity fences. Adopt in a staged, partial form for `TaskActor`: control views and generated gates for decision, terminal, pause, cancel, and resume authority first; do not delete the rich `TaskRecord` fields until every consumer is migrated.
- **Pillar 2 (property-based refinement proofs):** Adopt `pgregory.net/rapid` as a test-only dependency and add a generator convention that makes every `actorspec.Eval` action either register a refinement property or explicitly waive it. The properties are millisecond-scale and add no TLC state variables.
- **Pillar 3 (in-place generated-guard mutation):** Adopt as the default negative-control mechanism. Add guard identity to the spec generator and render mutants from the actual generated action, with a mutant-only `HoldFields` frame shadow to defeat self-blinding invariants. Migrate the existing synthetic and regex-based controls.

The change is feasible without increasing the TLC state space for Pillars 1 and 2: the existing control fields are reused, while the rich domain remains abstract at the `Ctrl` boundary. The largest migration risk is behavioral compatibility for the system shutdown marker exposed by `GET /workers`, `sofa workers`, and `WorkersView`; a read-only projection can preserve that API while persistence moves to `Ctrl`.

## 1. Problem Statement and Taxonomy of TLA+/Domain Gaps

### 1.1 Baseline architecture and why the gap exists

The relevant pipeline is:

```text
contracts/actors/*_spec.go
  -> nib/specgen (Parse -> ActorSpecIR -> GenerateGo / GenerateTLA)
  -> nib/actor/gen/** (generated actor + TLA)
  -> nib/actor/**/domain (hand-written rich domain)
  -> verification/tla/generated/** and proofs.lock.json
```

`contracts/actors/registry_spec.go`, `contracts/actors/task_spec.go`, and `nib/contracts/workerstate/worker_state_spec.go` declare `*Ctrl`, `*Domain`, and `//sofa:rpc` action functions. The spec action invokes the domain through `actorspec.Eval` and branches on a finite outcome. `nib/specgen/gen_go.go` lowers the action into generated Go, while `nib/specgen/gen_tla.go` lowers the same action into a TLA+ next-state relation.

The design correctly avoids putting arbitrary maps, strings, device lists, or timestamps into TLA+. The cost is that the generated TLA+ relation is an abstraction of the production domain:

```text
Ctrl transition  <-- outcome / projection --  Domain (unbounded/rich)
      ^                                              |
      |  assumed refinement                         |
      +----------------------------------------------+
```

The TLA+ model cannot prove that the Go domain actually returns the outcome it claims, nor that a domain mutation is compatible with the control precondition. It assumes those facts. Example tests, `VerifyDomainParity`, and negative controls are the current substitutes.

### 1.2 Taxonomy

#### Gap A: control-plane authority embedded in mutable domain data

This is the Issue #174 example. In `nib/actor/registry/types.go`:

```go
// ProcessRecord
Taints []string `json:"taints,omitempty"`
...
const TaintShuttingDown = "nib.system/shutting-down"
```

`Taints` is user-mutable through `UpdateTaints`, validated by `model.NormalizeTaints` (`nib/model/taints.go`) with `MaxTaintsPerEntity = 64` for ordinary tokens, and used by ordinary scheduling logic. The system marker is deliberately inserted after normalization, so a worker can carry up to 64 ordinary taints plus the marker:

- `acceptsNewWork` in `nib/actor/registry/domain/scheduler.go` explicitly checks `slices.Contains(taints, regtypes.TaintShuttingDown)` and then delegates to `ToleratesAll`.
- `normalizeTaintRequest` and `buildTaintSet` in `nib/actor/registry/domain/logic.go` special-case and restore the system marker.
- `UpdateTaintsWithProjection` returns `ShuttingDown` in `UpdateTaintsProjection`; the spec action `OnUpdateTaints` in `contracts/actors/registry_spec.go` copies that domain-derived boolean into `RegistryCtrl.WorkerShuttingDown`.
- `ArchiveShutdownWorker` and `archiveIdleShutdown` also discover shutdown status by inspecting `ProcessRecord.Taints`.

The result is that the control-plane fact “this worker is shutting down” has two representations: a domain slice element and `RegistryCtrl.WorkerShuttingDown`. A domain bug, a capacity-edge case near 64 user taints, or a toleration set can interfere with the lifecycle invariant. `nib/actor/registry/domain/scheduler.go` explicitly exists to prevent a shutdown worker from being scheduled even if a claim tolerates the marker.

The same pattern exists in weaker form elsewhere:

- `WorkerStateCtrl.Draining` and `domain.State.Draining` are both persisted (`nib/contracts/workerstate/worker_state_spec.go` and `nib/worker/gen/workerstate/domain/types.go`). `BeginReserve` in `nib/worker/gen/workerstate/domain/transitions.go` consults `st.Draining`, while the generated control projection consults `ctrl.Draining`.
- `TaskCtrl.Status` and `TaskRecord.Status` both carry the closed task lifecycle (`contracts/actors/task_spec.go` and `nib/actor/task/domain/state.go`). Many fields are duplicated as projection caches: `Attempt`, `CheckpointSeq`, `AppliedControlVersion`, `PendingDecisionID`, terminal state, artifact pin, and requeue/wait flags.

These are three different severities:

1. **System sentinel inside a user collection** (`Taints`/`TaintShuttingDown`): highest severity, because ordinary domain validation and capacity limits can affect control authority.
2. **Authoritative flag duplicated in both sides** (`Draining`, task lifecycle bits): high severity, because the two copies can diverge under a partial update or a future domain refactor.
3. **Derived projection cache** (`WorkerStatus`, `ActiveSlots`, `SlotPhase`, `ExecCount`): medium severity, because inconsistency is detectable but currently only partially checked.

#### Gap B: unverified refinement assumptions between `Ctrl` and `Domain`

The generated TLA+ action assumes that a domain outcome which reaches a branch is produced only in control states where the branch is valid. For example, `ClaimSlot` in `verification/tla/generated/ProcessRegistry.tla` requires the selected worker to be in `state.ready_workers`, not in `state.worker_shutting_down`, and below `state.worker_max_slots`. The production branch in `ProcessRegistryActor.ClaimSlot` computes `canAssign` from `Ctrl` after calling `a.logic.ClaimSlot(prevCtrl, sfDomIn4, req)` (`nib/actor/gen/registry/process_registry_actor.gen.go`). The domain has already mutated the cloned `Domain` state before `canAssign` is checked. If `canAssign` is false, the generated code skips the `Ctrl` grant but still returns the domain response and commits `nextDom` with `dirty = true`. That is a split-brain: a lease may exist in `Domain` while `Ctrl` does not record it. `RegistryLogic.VerifyDomainParity` does not compare worker taint authority, shutdown authority, or every claimed slot; it currently focuses on drain and owner-generation metadata (`nib/actor/gen/registry/logic.go`).

Analogous examples:

- `OnBeginReserve` in `nib/contracts/workerstate/worker_state_spec.go` evaluates `dom.BeginReserve(req)` first, then checks `ctrl.Initialized && !ctrl.Draining && ...` before updating `WorkerStateCtrl`. `workerstate.WorkerStateLogic.BeginReserve` ignores its `WorkerStateCtrl` argument (`nib/worker/gen/workerstate/service.go`). A domain implementation that sees a different drain state can return `ReserveAccepted` while the control branch declines the update.
- `TaskLogic.VerifyDomainParity` checks pending/answered human decisions only. It does not establish equivalence for `Status`, `Attempt`, `LeaseHeld`, `ClaimPending`, `CheckpointSeq`, or terminal receipts. `OnStartExecution` in `contracts/actors/task_spec.go` has a control branch condition that is evaluated after `dom.StartExecution(req)`.
- `UpdateTaintsProjection.ShuttingDown` is a domain-produced summary oracle. The control plane trusts the oracle rather than deriving authority from `RegistryCtrl.WorkerShuttingDown` or a generated control predicate.

The formal obligation is:

```text
for every reachable Domain state d, Ctrl state c, and request/input x:
  DomainInvariant(d) /\ CtrlInvariant(c)
  /\ o = DomainTransition(d, x)
  => CtrlAssumption(c, x, o) holds and Project(d', c) = GeneratedCtrlNext(c, o)
```

Today, no generated artifact checks this obligation. Hand-written tests cover selected examples, and the TLA+ model checks only the finite `Ctrl` relation.

#### Gap C: self-blinding TLA+ invariants and brittle negative controls

A TLA+ invariant is a post-state predicate over the next state. If an action clears the flag that enables the invariant in the same atomic step, a guard mutation can pass vacuously. The real `ReportProbeResults` action in `verification/tla/generated/ProcessRegistry.tla` contains both:

```tla
state' = [state EXCEPT
  !.idle_shutdown_retired = (state.worker_shutting_down[proj_worker_id] /\ state.worker_slots[proj_worker_id] = 0),
  !.worker_shutting_down = [state.worker_shutting_down EXCEPT ![proj_worker_id] = FALSE],
  !.worker_status = ... "DEAD"]
```

`Inv_ShutdownIdleNeverDead` in `contracts/actors/registry_spec.go` currently has an unconditional `!ctrl.IdleShutdownRetired` conjunct, which is why the existing test can detect certain faults. A future invariant shaped only as `worker_shutting_down[w] => worker_status[w] != "DEAD"` would be blinded by the same action because the action clears `worker_shutting_down` and sets `DEAD` together. The same hazard exists for `WorkerState.draining` and any “draining implies not reserving” obligation if `BeginReserve` both clears `draining` and installs a reservation.

Current negative controls are also inconsistent:

- `nib/specgen/formal_registry_shutdown_test.go` constructs synthetic actions `MutantArchiveBusyWorker` and `MutantMarkIdleShutdownDead` through `injectShutdownMutation`, rather than mutating real generated guards.
- `nib/specgen/formal_worker_draining_test.go` uses `stage16MutateWorkerAction` and regex matching over generated TLA text.
- `nib/specgen/gen_compose_task_worker_formal_test.go` contains `taskWorkerRemoveDrainGuard`, a regex replacement of a generated `WorkerAcceptStartTask` guard.
- `verification/tla/negative_control_issue155_test.go` uses `issue155ReplaceInAction` string replacement; `verification/tla/negative_control_stage13_test.go` uses `replaceStage13Once` and `assertStage13Violated`.

Those tests prove useful properties, but they are coupled to the emitted text and sometimes model a hand-crafted fault instead of the actual generated transition. A generator change can make a mutant fail to compile, fail silently by matching the wrong occurrence, or exercise a synthetic path that does not have the production action’s self-clearing behavior.

### 1.3 Concrete gap matrix

| Actor | Control authority | Domain representation | Current check | Gap |
|---|---|---|---|---|
| `ProcessRegistryActor` | `RegistryCtrl.WorkerShuttingDown`, `WorkerStatus`, `WorkerSlots`, `WorkerMaxSlots`, `ProbeNonce`, drain and owner-generation fields (`contracts/actors/registry_spec.go`) | `ProcessRecord.Taints`, `ProcessRecord.Status`, `State.ActiveDrain`, leases and pending queue (`nib/actor/registry/domain/state.go`) | `VerifyDomainParity` checks drain/owner generations; scheduler checks taints | Shutdown marker lives in user taint slice; `UpdateTaints` trusts domain summary; post-domain `canAssign` can decline after domain mutation |
| `TaskActor` | `TaskCtrl.Status`, `Attempt`, `LeaseHeld`, `ClaimPending`, `CheckpointSeq`, decision and terminal fields (`contracts/actors/task_spec.go`) | `TaskRecord.Status`, `Attempt`, `PendingDecisionID`, `TerminalStatus`, receipts, answer payload (`nib/actor/task/domain/state.go`) | `TaskLogic.VerifyDomainParity` covers human decisions only (`nib/actor/gen/task/logic.go`) | Duplicate lifecycle state and partial parity; no generated refinement for most outcomes |
| `WorkerState` | `WorkerStateCtrl.Initialized`, `Draining`, `CurrentProcess`, `MaxConcurrency`, active/slot maps (`nib/contracts/workerstate/worker_state_spec.go`) | `domain.State.ProcessID`, `MaxConcurrency`, `Draining`, `Active`, `Completed`, `ExecCount` (`nib/worker/gen/workerstate/domain/types.go`) | Generated parity hook exists in `task_worker_machine.gen.go`; no `WorkerStateLogic.VerifyDomainParity` implementation | Same drain/identity fact has two writable copies; generated branch check runs after domain mutation |
| `MergeActor` | `MergeCtrl` dispatch queue, phase, in-flight, pending acks, epoch (`contracts/actors/merge_spec.go`) | Rich ticket/task records in `MergeDomain` | TLA model and hand-written tests | No `Taints`-style system sentinel in the Ctrl projection; still benefits from refinement and guard-mutation conventions |
| `PublicationActor` | `PublicationCtrl` phase, operation coordinates, epoch, release bits (`contracts/actors/publication_spec.go`) | Publication domain records | TLA model and hand-written tests | Has many finite control coordinates and a large TLC footprint (1,161,057 states); guard-mutation harness is useful, but adding control ownership variables now would be costly |

## 2. Pillar 1 — Control-Owned Authority and Generated Hard Gates

### 2.1 Contract

The control/domain split should become a type-level contract rather than a comment:

1. **`Ctrl` owns authority.** A lifecycle bit, fence, or permission that determines whether an action is legal is stored only in `Ctrl`.
2. **`Domain` receives a read-only `ControlView`.** Domain functions receive the control view needed for pure decisions. They may read it, but cannot mutate it. Rich domain records remain in `Domain`.
3. **Generated code computes the control transition from `(Ctrl, outcome, projection)`.** The generated branch that updates `Ctrl` should be extracted into package-private pure transition helpers, rather than duplicated in each actor method. This makes the same logic available to property tests and makes post-domain drift detectable.
4. **A generated gate runs before the domain transition.** Control-only preconditions are evaluated from `Ctrl` before `dom.*` is called. If the operation cannot be represented as a domain verdict, the gate returns a generated typed rejection/error before mutation. Domain-dependent eligibility is enforced by passing a control-filtered candidate set into the domain rather than by checking after mutation.
5. **The commit fence is defense in depth.** If a domain returns an outcome that violates the control gate or the generated control transition cannot consume it, the actor rolls back the cloned domain and fails the turn; it never commits a split-brain or exposes a success response.
6. **API/UI projections are derived.** If an old API expects a system marker inside `Taints`, the read projection computes it from `Ctrl`; it is never persisted back into `ProcessRecord.Taints`.

### 2.2 Generator and DSL design

#### 2.2.1 Extend the IR with control ownership and views

`nib/specgen/ir.go` already has `CtrlFieldIR`, `ParamIR`, `GuardIR`, `StageIR`, and `ActorSpecIR`, and `nib/specgen/parser.go` resolves `actorspec.Eval` calls and projections. Extend the parser/IR with:

- `ControlViewIR`: a named, read-only view generated from `Ctrl` fields. Example generated type:

```go
// Generated in the actor package from RegistryCtrl.
type RegistryControlView struct {
    WorkerShuttingDown map[string]bool
    WorkerStatus       map[string]string
    ReadyWorkers       []string
    WorkerMaxSlots     map[string]int
    WorkerSlots        map[string]int
    DrainActive        bool
    DrainHolder        string
    DrainOwner         string
    DrainGen           uint64
    DrainEpoch         uint64
    OwnerActiveGen     map[string]uint64
    OwnerPendingGen    map[string]uint64
}
```

- A `ControlView` parameter on the spec domain interface where a transition needs control facts. The generated logic constructs it from `prevCtrl` before calling the domain. This changes existing interfaces from forms such as `ClaimSlot(req)` to forms such as `ClaimSlot(view RegistryControlView, req)`, which is a mechanical generated-code change because the domain and generated logic are maintained together.
- An explicit ownership annotation for fields that are authoritative control state versus rich domain state. The exact spelling can follow existing `//tla:...` and `//sofa:...` directives; the required semantics are that the generator refuses to copy a control-owned field from a domain outcome into `Ctrl` unless the outcome carries a typed, generated projection.

#### 2.2.2 Generate control-only preflight gates

Not every rejection can be expressed as an early return without changing the domain response contract. Therefore use two complementary generated forms:

**Form A — structural candidate filtering (preferred).** When a domain method ranges over candidates or reads eligibility, generated code passes an explicit `ControlView` or `EligibleWorkers` projection built from `Ctrl`. The domain never decides whether a control-owned worker is eligible; it can only choose among candidates that pass the generated view. This is the right mechanism for `ProcessRegistry` placement and should be the primary hard gate there. In generated pseudocode:

```go
view := controlView(prevCtrl)
// Only ControlView-derived workers are visible to placement.
eligible := view.EligibleWorkers()
if len(eligible) == 0 {
    return nil, actorrt.ErrControlGate
}
proj, resp, err := a.logic.ClaimSlotFor(eligible, sfDomIn, req)
```

The TLA+ counterpart is the existing guard on `state.ready_workers`, `~state.worker_shutting_down`, and capacity. The production domain no longer re-implements that guard through `ProcessRecord.Taints`.

**Form B — action-level preflight gate.** For a control-only rule that must reject the whole RPC, add a marker to `nib/actorspec/markers.go`, for example a proposed `Ctx.ControlGate(cond bool)` or a typed `Ctx.ControlGate(cond bool, outcome T)`. The parser adds the condition to `ActionIR` as a `ControlGateIR`. The Go generator lowers it before the first domain `Eval` call in the generated method. When a typed outcome is supplied and the response DTO has a generated outcome field, the gate returns a response derived from that outcome; otherwise it returns `actorrt.ErrControlGate` and the API boundary maps it to a conflict error. The TLA+ generator adds the same predicate to the action’s pre-state guards. This is deliberately narrower than `s.Require`: `Require` is a spec-action firewall, while `ControlGate` is an authority assertion that must execute before the domain transition.

For `ProcessRegistry.UpdateTaints`, the proposed gate is: if the request contains a reserved system taint such as `nib.system/shutting-down`, reject before calling `domain.UpdateTaintsWithProjection`, unless a dedicated control-owned shutdown action is being invoked. The domain update function should see only ordinary taints.

#### 2.2.3 Extract generated control-transition helpers

`nib/specgen/gen_go.go` currently emits the outcome switch inline in each generated actor method (for example `ProcessRegistryActor.ClaimSlot` and `ProcessRegistryActor.UpdateTaints`). Generate a package-private helper per action, for example:

```go
func applyClaimSlotCtrl(ctrl RegistryCtrl, req *regtypes.ClaimSlotReq, proj regtypes.ClaimProjection) (RegistryCtrl, bool)
func applyUpdateTaintsCtrl(ctrl RegistryCtrl, req *regtypes.UpdateTaintsReq, proj regtypes.UpdateTaintsProjection) (RegistryCtrl, bool)
```

The actor method calls the helper only after the generated gate and outcome checks. The helper is what Pillar 2 property tests compare against the domain projection. This removes an important source of test drift: a refinement test cannot accidentally encode a second, slightly different copy of the generated control branch.

### 2.3 Actor audit

#### 2.3.1 `ProcessRegistryActor`

**Control-owned (authoritative):**

- `RegistryCtrl.WorkerStatus`, `WorkerMaxSlots`, `WorkerSlots`, `ProbeNonce`, `WorkerShuttingDown`, `WorkerTainted` (the abstract “user taint set is non-empty” bit), `ReadyWorkers`, `SuspectWorkers`, `ClaimHeld`, `ClaimWorker`, `DrainPhase`, `DrainActive`, `DrainHolder`, `DrainOwner`, `DrainEpoch`, `DrainGen`, `OwnerActiveGen`, `OwnerPendingGen`, and `IdleShutdownRetired` in `contracts/actors/registry_spec.go`.
- `WorkerShuttingDown` is already present in `RegistryCtrl`; it should become the sole persisted authority for shutdown lifecycle state.

**Domain-owned (rich evidence):**

- `ProcessRecord` fields for identity, metadata, resources, devices, `SupportedExecutors`, user taints (excluding system markers), registration timestamps, and probe diagnostics (`nib/actor/registry/types.go`).
- `State.Leases`, `LeaseKeys`, `PendingQueue`, `ClosedClaims`, `ClaimIssuances`, pending dead acks, and drain reservation evidence in `nib/actor/registry/domain/state.go`. Where a rich record needs a control coordinate, it stores the coordinate as evidence, but the generated control transition remains the only writer of the control map.

**Required changes:**

1. Remove `TaintShuttingDown` from the persisted `ProcessRecord.Taints` set and from `normalizeTaintRequest`/`buildTaintSet` (`nib/actor/registry/domain/logic.go`). Keep the token constant for API compatibility and read-only projection.
2. Introduce a control-owned shutdown action (for example `OnBeginShutdown`/`BeginWorkerShutdown`) that updates `RegistryCtrl.WorkerShuttingDown` without a domain taint mutation. A control-only action that updates `Ctrl` directly is already representable in the spec DSL; alternatively the transition can pass a `ControlView` and a domain-free gate. `ProcessRegistryActor` should expose this operation to `nib/server/evacuation.go` and the CLI shutdown producer.
3. Change `RegistryDomain.ClaimSlot`/`ClaimSlotWithProjection` and the scheduler (`nib/actor/registry/domain/scheduler.go`) to consume `ControlView.EligibleWorkers` and `ControlView.WorkerShuttingDown`; remove `slices.Contains(taints, TaintShuttingDown)` from `acceptsNewWork`. `model.ToleratesAll` continues to handle only user tolerations versus user taints.
4. Replace `UpdateTaintsProjection.ShuttingDown` with a generated control projection that cannot imply control authority. `UpdateTaints` mutates only user taints and returns the normalized user taint set or a generated non-empty flag; `WorkerShuttingDown` changes only through the shutdown control action.
5. Remove `BeforeSave: projectWorkerBatch` as an authority path (`nib/actor/gen/registry/actor.go`, `nib/actor/gen/registry/logic.go`). `projectWorkerBatch` and `projectWorkerTaints` may remain temporarily as legacy load migration, but normal saves must derive read-only projections from `Ctrl` and domain evidence, never overwrite control authority from a user taint slice.
6. Extend `RegistryLogic.VerifyDomainParity` (or replace it with generated parity) to check the generated `ControlView` projection: user taint bijection, worker status, slot counts, and shutdown-control consistency. The existing drain and owner-generation checks stay.
7. Update the read APIs. `ListProcesses`/worker DTOs can project the legacy `nib.system/shutting-down` token into a computed `Taints` view from `RegistryCtrl.WorkerShuttingDown`. `nib/server/evacuation.go`, `internal/cli/workers_cmd.go`, and `web/src/views/WorkersView.vue` remain source-compatible while their writes are redirected to the new control action. `AllowSystemTaintMutation` can remain a deprecated request field in the wire DTO, but a server adapter must translate it to the control action and reject direct actor attempts to put the token back into `ProcessRecord.Taints`.

The TLA+ effect is deliberately small. `WorkerShuttingDown` already exists in `RegistryCtrl`; removing the sentinel from user taints does not add a TLA+ variable. The existing `Inv_ShutdownTainted` must be revisited because “shutdown implies user taint” is no longer the right rule; replace it with an invariant over the generated read projection or remove the coupling and keep `WorkerShuttingDown` independent. The `ProcessRegistry` proof currently explores 20,066 distinct states (`verification/tla/generated/proofs.lock.json`); this migration should stay in the same order of magnitude.

#### 2.3.2 `TaskActor`

**Control-owned (authoritative):**

- `TaskCtrl.Status`, `Attempt`, `LeaseHeld`, `ClaimPending`, `CheckpointSeq`, `ControlVersion`, `DecisionID`, `DecisionPresent`, `DecisionAnswered`, `TerminalStatus`, `TerminalAcked`, `ArtifactPinned`, `PendingReleases`, `RequeueAfterRelease`, and `WaitForHumanAfterRelease` (`contracts/actors/task_spec.go`).

**Domain-owned (rich evidence):**

- `TaskRecord.Spec`, `TaskID`/`Generation`, `LeaseID`, `LeaseKey`, `PendingClaimKey`, process/app attribution, checkpoint digests/history, `DecisionAnswer` payload, `IssuedAt`/`SubmitDeadline`/`UpdatedAt`, pause provenance, cancel-abort retention, terminal receipt/tombstone, artifact metadata, and event sequencing (`nib/actor/task/domain/state.go`).

The current implementation duplicates many control fields onto `TaskRecord`: `Status`, `Attempt`, `CheckpointSeq`, `AppliedControlVersion`, `PendingDecisionID`, `TerminalStatus`, `RequeueAfterRelease`, `WaitForHumanAfterRelease`, `ArtifactPin`, and related pause/terminal flags. A full deletion of those fields is not a safe first slice because they are used throughout `nib/actor/task/domain/{submit,bind,control,terminal}.go`, persistence tests, and projections.

Adopt a staged design:

1. Generate `TaskControlView` and a generated `apply<Action>Ctrl` helper for every `On*` action.
2. Add preflight gates from the control-only portions of `OnStartExecution`, `OnCompleteTask`, `OnPauseTask`, `OnResumeTask`, `OnCancelTask`, `OnAckTaskTerminal`, and `OnConfirmRelease`. The gates run from `TaskCtrl` before the domain mutation; domain verdicts may still reject on rich evidence (lease tuple, answer payload, receipt, timestamps).
3. Make the domain functions consume the generated view for the duplicated control facts. Initially keep the rich `TaskRecord` fields as evidence and assert equality with the generated view through a generated parity function; do not let `TaskLogic.VerifyDomainParity` remain limited to pending/answered human decisions.
4. Only after all callers and tests use the generated view should the duplicated fields be renamed or removed. This avoids a large, high-risk persistence migration in the same change as the refinement harness.

The `Task` proof currently has 1,174 distinct states; the composed `TaskRegistryCluster` has 637,150. The staged view migration should not add TLA+ variables, but any change to generated guards must be rechecked by both models. Full `TaskRecord.Status` removal should be treated as a later structural cleanup rather than as part of Issue #174 phase one.

#### 2.3.3 `WorkerState`

**Control-owned (authoritative):**

- `WorkerStateCtrl.Initialized`, `Draining`, `CurrentProcess`, `MaxConcurrency`, `ActiveCount`, `SlotPhase`, `SlotOwner`, `SlotAborted`, `SlotPaused`, `DrainEntryActive`, `DrainExplicitAbort`, `Completed`/`CompletedOwner`/`CompletedOrder`, and `ExecCount` (`nib/contracts/workerstate/worker_state_spec.go`).

**Domain-owned (rich evidence):**

- `domain.State.ProcessEpoch`, rich active-entry fields such as `TaskID`, `Generation`, `Attempt`, `LeaseID`, pause checkpoint result fields, and `PauseHandoffs`/ledger internals (`nib/worker/gen/workerstate/domain/types.go` and `nib/worker/gen/workerstate/domain/ledgers.go`).

The immediate safety fix is to remove `Draining` from `domain.State` and pass `Draining`/identity/capacity in a generated `WorkerStateControlView`. `BeginReserve` must not inspect `st.Draining`; the generated gate checks `ctrl.Draining` first, and the domain receives only the view. `BeginShutdown` becomes a control-only transition (or a domain call that receives the view but cannot write a duplicate `Draining` field).

The same approach applies to `ProcessID`/`CurrentProcess` and `MaxConcurrency`: retain `ProcessEpoch` and rich active entries in the domain, but treat the current process fence and capacity as control inputs. `OnSelfFenceRotate` currently resets both sides; with a single authority, the generated control transition resets `Ctrl` and the domain only clears rich ledgers.

`WorkerStateLogic` already has a generated parity hook available through `task_worker_machine.gen.go`, but no implementation. Add one after the view migration, and require generated refinement tests for `BeginReserve`, `BeginShutdown`, `CommitLaunch`, `RollbackReserve`, `RequestAbort`, `RequestPause`, `SettleActive`, and `SelfFenceRotate`. The `TaskWorker` proof has 473 states and the cluster has 137,837; this is the cheapest place to prove the control/domain separation.

### 2.4 Why this is a hard gate rather than a post-check

The current generated code often performs the control branch check after the domain call. For example, `ProcessRegistryActor.ClaimSlot` calls `a.logic.ClaimSlot` and then evaluates `canAssign`; `OnBeginReserve` calls `dom.BeginReserve` before checking `!ctrl.Draining`. A post-check can prevent a bad `Ctrl` write, but cannot prevent the domain from having already allocated a lease, reserved a slot, or staged an event in its clone. A commit fence can reject the whole turn, but it does not make the illegal domain transition impossible and it may change an API response to an error after side effects were prepared.

Pillar 1 therefore does three things in order:

1. Generate a control gate/view before the domain call whenever the condition is entirely control-owned.
2. For domain-dependent placement, filter the candidate set structurally before calling the domain and pass the generated `ControlView`.
3. Retain a generated commit fence that rolls back if a buggy domain nevertheless returns an outcome inconsistent with the gate. This is a safety net, not the primary mechanism.

## 3. Pillar 2 — Property-Based Refinement Proofs

### 3.1 Obligation shape

The goal is not to prove an unbounded Go implementation in TLC. It is to check the specific refinement obligations that the TLA+ abstraction assumes, using generated inputs and the actual pure domain functions:

```text
forall generated inputs x:
  DomInv(d) /\ CtrlInv(c)
  => (DomainPredicate(d, view, x) => CtrlAssumption(c, x, outcome))
```

where `DomainPredicate` is the precondition under which the domain returns an outcome or modifies a rich value. The test must make vacuity visible: it records how often the antecedent was true and how often each outcome was observed, and fails if the obligation was never exercised. For a pure projection equality, the property is:

```text
forall generated inputs x:
  let (d', o) = DomainTransition(d, view, x)
  in  Project(d') = GeneratedCtrlNext(Project(d), o)
```

This runs in Go, not TLC. A few thousand samples take milliseconds to low seconds and do not add any TLA+ state.

### 3.2 Codegen/convention hook

Use a small, explicit annotation on the spec statement that owns an `actorspec.Eval` call. For example, propose a directive parsed by `nib/specgen/parser.go`:

```go
//sofa:refinement id=registry.claim.shutdown-authority test=TestRefinementRegistryClaimShutdown
//sofa:refinement id=registry.taint.update-authority test=TestRefinementRegistryTaintUpdate
proj := actorspec.Eval[regtypes.ClaimProjection](dom.ClaimSlot(req))
```

The directive is not a runtime marker; it is consumed by `nib/specgen` and removed from production code. Add a `RefinementIR` beside `ActionIR` and `GuardIR` in `nib/specgen/ir.go`:

- `ID`, `Action`, `EvalLine`, `EvalColumn`, `Outcomes` (derived from the exhaustive switch), and `TestName`.
- The parser checks that the named test exists in the generated package or a declared test package. To make this a compile-time obligation, `GenerateGo` emits a test-only file (for example `refinement_manifest.gen_test.go`) that references each declared function in a typed list:

```go
type refinementCase struct {
    ID       string
    Action   string
    Outcomes []string
    Check    func(*rapid.T)
}

var refinementManifest = []refinementCase{
    {ID: "registry.claim.shutdown-authority", Action: "ClaimSlot", Outcomes: []string{"ClaimGranted", "ClaimGrantedDraining"}, Check: TestRefinementRegistryClaimShutdown},
}
```

The generated test runner runs each case with `rapid.Check`, reports the obligation ID, and fails on a missing result or an outcome that is never observed. A separate generator test can use `go/packages` type information to reject an `actorspec.Eval` action that has no refinement case and no explicit `//sofa:refinement-waiver` with a reason.

The directive can initially be attached to the whole action rather than a single expression. That is more ergonomic because one property often covers several outcomes. The generator still records the exact `Eval` line/column in `ActionIR` and `StageIR` so reviewers can see which branch is covered.

### 3.3 Which library?

There is no `pgregory.net/rapid` dependency in the current module, and the existing property-style test in `nib/actor/registry/domain/scheduler_prop_test.go` uses a local `propPRNG` and fixed seeds (`propSeedCount = 4`, `propStepsPerSeed = 3000`). That test is valuable, but it does not provide shrinking, registered example generation, or a standard obligation runner.

Adopt `pgregory.net/rapid` as a test-only dependency:

- It runs as ordinary `go test` without requiring a separate `go test -fuzz` duration, so every normal CI run executes the refinement obligations.
- It supports generated values and shrinking when a counterexample is found.
- It avoids making the refinement hook depend on the fuzz engine’s corpus lifecycle.

Keep `testing.F` for grammar-level fuzzing of parser/validator inputs and for long-running optional fuzz jobs. A `testing.F` target by itself executes only its seed corpus during ordinary `go test`; it does not continuously generate inputs unless `-fuzz` is supplied. Therefore `testing.F` is not sufficient as the default CI mechanism for the refinement obligations, while `rapid` is.

If adding a dependency is temporarily unacceptable, a short-term fallback is a deterministic `rapid`-compatible adapter backed by `testing/quick`; however, that loses shrinking and should be treated as an interim measure, not the target design.

### 3.4 Copy-ready property examples

The examples below are written against the current domain packages and show the shape of the proposed generated-transition hook. Names such as `applyClaimSlotCtrl` and `applyOnStartExecutionCtrl` are proposed generated helpers from §2.2.3; names already present in the repository are marked with their real packages.

#### 3.4.1 `ProcessRegistryActor`: shutdown authority and claim eligibility

The first property checks the current dangerous seam directly: a worker with the reserved shutdown marker cannot be granted a new claim, even when the request tolerates that marker. The post-Pillar-1 variant checks the `ControlView` instead of the domain taint list.

```go
package registry

import (
    "slices"
    "testing"
    "time"

    "github.com/stretchr/testify/require"
    "pgregory.net/rapid"

    regtypes "github.com/lonegunmanb/sofa/nib/actor/registry"
    registrydomain "github.com/lonegunmanb/sofa/nib/actor/registry/domain"
)

func TestRefinementRegistryClaimShutdown(t *testing.T) {
    var witnesses int
    rapid.Check(t, func(rt *rapid.T) {
        pid := rapid.SampledFrom([]string{"w1", "w2"}).Draw(rt, "pid")
        userTaints := rapid.SliceOfN(
            rapid.SampledFrom([]string{"gpu", "canary", "zone/a"}), 0, 63,
        ).Draw(rt, "user_taints")
        tolerations := append(append([]string(nil), userTaints...),
            regtypes.TaintShuttingDown)

        st := registrydomain.NewState()
        st.Processes[pid] = regtypes.ProcessRecord{
            ProcessID:              pid,
            MaxConcurrency:         1,
            Status:                 regtypes.StatusHealthy,
            Taints:                 append(append([]string(nil), userTaints...), regtypes.TaintShuttingDown),
            AllocatableMilliCPU:    1000,
            AllocatableMemoryBytes: 1 << 20,
        }
        now := time.Unix(0, 0).UTC()
        proj, resp, err := registrydomain.ClaimSlotWithProjection(
            &st, regtypes.ControlSnapshot{}, registrydomain.Policy{}.Normalized(),
            &regtypes.ClaimSlotReq{
                LeaseKey: "refine-claim", OwnerActorType: "TaskActor",
                OwnerActorID: "task-1", IssuedAt: now,
                Tolerations: tolerations,
            }, now,
        )
        if err != nil || resp == nil {
            rt.Fatalf("unexpected claim error: %v", err)
        }
        if proj.Outcome() == regtypes.ClaimGranted || proj.Outcome() == regtypes.ClaimGrantedDraining {
            rt.Fatalf("shutdown worker selected: %s", proj.WorkerID)
        }
        witnesses++
    })
    require.Positive(t, witnesses, "property must exercise at least one shutdown rejection witness")
}
```

Once Pillar 1 lands, replace the `Taints` field setup with a generated `RegistryControlView{WorkerShuttingDown: map[string]bool{pid: true}}` and assert that `ControlView.EligibleWorkers` excludes `pid` before `ClaimSlotWithProjection` is called.

The second registry property checks ordinary taint updates cannot remove a control-owned shutdown marker and cannot exceed the bounded taint limit:

```go
func TestRefinementRegistryTaintUpdateAuthority(t *testing.T) {
    var rejected, applied int
    rapid.Check(t, func(rt *rapid.T) {
        before := rapid.SliceOfN(
            rapid.SampledFrom([]string{"gpu", "canary", "zone/a"}), 0, 60,
        ).Draw(rt, "before")
        change := rapid.SliceOfN(
            rapid.SampledFrom([]string{"gpu", "zone/b", "nib.system/shutting-down"}), 0, 8,
        ).Draw(rt, "change")
        shutdown := rapid.Bool().Draw(rt, "shutdown")
        st := registrydomain.NewState()
        initial := append([]string(nil), before...)
        if shutdown {
            initial = append(initial, regtypes.TaintShuttingDown)
        }
        st.Processes["w1"] = regtypes.ProcessRecord{
            ProcessID: "w1", MaxConcurrency: 1, Status: regtypes.StatusHealthy,
            Taints: initial,
        }
        req := &regtypes.UpdateTaintsReq{
            ProcessID: "w1", Mode: regtypes.TaintUpdateModeAdd, Add: change,
        }
        proj, _, err := registrydomain.UpdateTaintsWithProjection(
            &st, regtypes.ControlSnapshot{}, registrydomain.Policy{}.Normalized(),
            req, time.Unix(0, 0).UTC(),
        )
        if err != nil {
            rejected++
            return
        }
        if shutdown && !slices.Contains(st.Processes["w1"].Taints, regtypes.TaintShuttingDown) {
            rt.Fatalf("ordinary taint update removed the shutdown authority")
        }
        if !shutdown && slices.Contains(st.Processes["w1"].Taints, regtypes.TaintShuttingDown) {
            rt.Fatalf("ordinary taint update inserted the reserved shutdown authority")
        }
        if len(st.Processes["w1"].Taints) > 65 {
            rt.Fatalf("taint update exceeded 64 ordinary taints plus the protected marker")
        }
        if proj.Outcome == regtypes.TaintsApplied {
            applied++
        }
    })
    require.Positive(t, rejected, "property should cover rejected oversized/invalid updates")
    require.Positive(t, applied, "property should cover accepted taint updates")
}
```

Before Pillar 1, this property catches both accidental removal and unauthorized insertion of the marker; the second branch should fail against the current `buildTaintSet`, because ordinary validation does not reject `TaintShuttingDown` as an input token. After Pillar 1, `UpdateTaints` should reject reserved marker changes through the generated control gate and preserve the `ControlView` bit. The update is deliberately `ModeAdd` so the property isolates authority handling from set replacement semantics; add a `ModeSet`/`ModeRemove` branch once the control gate exists.

#### 3.4.2 `TaskActor`: generated control transition equals domain projection

This property binds a real domain outcome to the generated control transition:

```go
package task

import (
    "testing"
    "time"

    "github.com/stretchr/testify/require"
    "pgregory.net/rapid"

    tasktypes "github.com/lonegunmanb/sofa/nib/actor/task"
    taskdomain "github.com/lonegunmanb/sofa/nib/actor/task/domain"
    "github.com/lonegunmanb/sofa/nib/model"
)

func TestRefinementTaskStartExecution(t *testing.T) {
    var accepted int
    rapid.Check(t, func(rt *rapid.T) {
        status := rapid.SampledFrom([]model.TaskStatus{
            model.TaskStatusQueued, model.TaskStatusLaunching,
            model.TaskStatusRunning, model.TaskStatusPaused,
        }).Draw(rt, "status")
        attempt := uint64(rapid.IntRange(0, 3).Draw(rt, "attempt"))
        dom := taskdomain.State{Task: &taskdomain.TaskRecord{
            TaskID: "task-1", Generation: 1, Attempt: attempt,
            LeaseID: "lease-1", Status: status,
        }}
        ctrl := TaskCtrl{
            Status:         string(status),
            LeaseHeld:      status == model.TaskStatusLaunching || status == model.TaskStatusRunning,
            Attempt:        attempt,
            TerminalStatus: "none",
        }
        req := &tasktypes.StartExecutionReq{
            TaskID: "task-1", Generation: 1, Attempt: attempt, LeaseID: "lease-1",
        }
        outcome, resp := taskdomain.StartExecution(&dom, req, time.Unix(0, 0).UTC())
        if resp == nil {
            rt.Fatalf("%s", "nil StartExecution response")
        }
        ctrl = applyOnStartExecutionCtrl(ctrl, req, outcome) // proposed generated helper
        if outcome == taskdomain.StartExecutionAccepted {
            accepted++
            if !ctrl.LeaseHeld || ctrl.Status != string(model.TaskStatusRunning) ||
                dom.Task.Status != model.TaskStatusRunning {
                rt.Fatalf("domain/control transition diverged for outcome %s", outcome)
            }
        }
    })
    require.Positive(t, accepted, "property must observe accepted start-execution branches")
}
```

The key assertion is not merely “the domain returned accepted”: it is “the generated control transition and the rich task record agree on the finite lifecycle bit that TLA+ models.” `TaskLogic.VerifyDomainParity` should eventually use the same generated transition/projection; this property would catch a future divergence in `OnStartExecution` before an actor turn saves the envelope.

#### 3.4.3 `WorkerState`: draining is a hard gate

```go
package workerstate

import (
    "reflect"
    "testing"

    "github.com/stretchr/testify/require"
    "pgregory.net/rapid"

    workerdomain "github.com/lonegunmanb/sofa/nib/worker/gen/workerstate/domain"
)

func TestRefinementWorkerStateDrainGate(t *testing.T) {
    var accepted, drainingRejected int
    rapid.Check(t, func(rt *rapid.T) {
        draining := rapid.Bool().Draw(rt, "draining")
        key := rapid.SampledFrom([]string{"a1", "a2"}).Draw(rt, "key")
        st := workerdomain.NewState("p1", 1, 2)
        st.Draining = draining
        ctrl := WorkerStateCtrl{
            Initialized: true, CurrentProcess: "p1", MaxConcurrency: 1,
            Draining: draining,
        }
        req := workerdomain.BeginReserveReq{
            TaskID: "task-1", Generation: 1, Attempt: 1,
            LeaseID: "lease-1", ProcessID: "p1", ExecutorSupported: true, Key: key,
        }
        before := st.Clone()
        outcome, _ := workerdomain.BeginReserve(&st, req)
        if draining {
            if outcome != workerdomain.ReserveDraining {
                rt.Fatalf("draining worker accepted reservation: %s", outcome)
            }
            if !reflect.DeepEqual(before.Active, st.Active) {
                rt.Fatalf("draining worker mutated active ledger before rejection")
            }
            drainingRejected++
        } else if outcome == workerdomain.ReserveAccepted {
            accepted++
            if !ctrl.Initialized || len(st.Active) > ctrl.MaxConcurrency {
                rt.Fatalf("accepted reservation violated control bounds")
            }
        }
    })
    require.Positive(t, accepted, "property must exercise accepted reservations")
    require.Positive(t, drainingRejected, "property must exercise draining rejections")
}
```

After the `ControlView` migration, replace the direct `st.Draining` assumption with `view := WorkerStateControlView{Draining: ctrl.Draining, CurrentProcess: ctrl.CurrentProcess, ...}` and assert that the generated gate rejects before `dom.BeginReserve` is called. This example also demonstrates the anti-vacuity rule: `accepted` and `draining` branches are both required to occur.

### 3.5 Ergonomics and anti-vacuity rules

Every generated obligation should have a small result object:

```go
type RefinementResult struct {
    ID          string
    Action      string
    Examples    int
    Witnesses   int
    Outcomes    map[string]int
    ShrunkError string
}
```

The runner fails when `Witnesses == 0` or a declared outcome is never observed. This is essential for implications such as `DomainPredicate => CtrlAssumption`: a domain that always rejects the antecedent would otherwise pass the property. The existing `scheduler_prop_test.go` pattern of asserting positive counts for each operation is a useful precedent (`assert.Positive(t, total.granted)`, `total.queued`, `total.rejected`, and so on), but the generated harness should make those counters mandatory rather than optional.

## 4. Pillar 3 — In-Place Guard-Mutation Negative Controls

### 4.1 Current mechanism and its limits

The formal test system already has a useful pattern:

- `verification/tla/negative_control_stage13_test.go` implements `replaceStage13Once`, `assertStage13Violated`, and trace checks around `tlcrunner.Result`.
- `nib/specgen/formal_registry_shutdown_test.go` mutates a copy of the rendered `ProcessRegistry.tla`, and `nib/specgen/formal_worker_draining_test.go` mutates an action in memory.
- `nib/specgen/gen_compose_task_worker_formal_test.go` uses `taskWorkerRemoveDrainGuard` to change one generated guard in `WorkerAcceptStartTask`.

The problems are:

1. Regexes and string counts couple tests to whitespace and generated layout.
2. Some tests add synthetic actions through `injectShutdownMutation` instead of changing the actual action that production uses.
3. A mutation that only replaces a guard with `TRUE` can still be defeated by an action that clears the flag the invariant reads.

### 4.2 Proposed `specgen` mutation API

Add guard identity at the IR/generator layer:

- Add `ID` to `GuardIR` (and to the lowered guard representation in `StageIR`) in `nib/specgen/ir.go`. Derive a stable default such as `<Action>#<source-order>` and allow a readable override through a future `//sofa:guard id=...` directive. The existing `Line`/`Col` fields remain available for diagnostics.
- Change `tlaPath.guards` in `nib/specgen/gen_tla.go` from a raw `[]string` to a slice carrying the `GuardID`, expression, and source origin. `guardStage` and `ifStage` append through one helper.
- Export a pure mutation renderer from `nib/specgen`:

```go
type GuardMutation struct {
    Action       string
    GuardID      string
    ReplaceWith  string   // e.g. "TRUE", or the inverse predicate
    HoldFields   []string // pre-state fields to frame-shadow in the mutant
}

func RenderGuardMutant(ir *ActorSpecIR, mutations ...GuardMutation) (tla, cfg []byte, report MutationReport, err error)
```

`RenderGuardMutant` operates on the `ActorSpecIR` and feeds the normal TLA+ renderer. It is not a post-render string replacement. It rejects an unknown action, unknown guard ID, duplicate match, or unknown control field. `MutationReport` records the resolved guard source position and the number of substitutions, so a generator refactor cannot silently produce an unmutated proof.

### 4.3 Defeating self-blinding with frame shadowing

The mutation must execute the **real generated action body**, not a synthetic action. For a guard that gates a lifecycle transition, disable or invert the actual guard and optionally apply `HoldFields` to the mutant’s next-state expression. A hold field is rendered as a pre-state frame:

```tla
\* actual generated action:
\*   guard /\ state' = CanonicalizeState([state EXCEPT !.draining = TRUE], ...)
\*
\* mutant (guard disabled, draining held):
\*   TRUE /\ state' = CanonicalizeState([state EXCEPT
\*       !.draining = state.draining], ...)
```

The exact implementation can be an optional `HoldFields` argument to the existing `pendingState`/`renderPath` path in `nib/specgen/gen_tla.go`, which already constructs the `CanonicalizeState([state EXCEPT ...])` expression. Holding a field means excluding its generated assignment from the mutant next-state value and replacing it with the pre-state value. All other generated assignments, outbound events, reminders, and network effects remain those of the real action.

Why this defeats the reported self-blinding case:

1. Suppose the actual action is `ReportProbeResults` and the invariant is `worker_shutting_down[w] => worker_status[w] != "DEAD"`. The real action sets `worker_shutting_down[w] = FALSE` and `worker_status[w] = "DEAD"` together.
2. A plain guard mutant `eligible = TRUE` can still pass because the post-state has the flag false.
3. A guard mutant `{GuardID: "ReportProbeResults#2", ReplaceWith: "TRUE", HoldFields: []string{"worker_shutting_down"}}` keeps the pre-state shutdown bit true while letting the real action mark the worker `DEAD`. The invariant now observes the forbidden combination.
4. The test asserts that the counterexample trace ends in the real action name (`ReportProbeResults`), not a synthetic `MutantMarkIdleShutdownDead`, and that the mutation report contains exactly one resolved guard. This is both less brittle and stronger.

The same pattern applies to `TaskWorker`:

- `OnBeginReserve` guard `~state.draining` + `HoldFields: {"draining"}` demonstrates that a drain-clearing bug cannot hide a reservation admitted while draining.
- `OnBeginShutdown` + `HoldFields: {"slot_aborted"}` can expose a shutdown action that aborts a running slot without `DrainExplicitAbort`.

There is an important limit: a negative control proves that the invariant is sensitive to the mutated transition; it does not prove the production implementation for all inputs. Pillar 2 supplies the input-level refinement check. For invariants that are genuinely historical (a flag may legally clear, but the past fact must still constrain future states), add a small monotonic ghost/latch variable to the production TLA+ model or a transition property. Do not add such variables silently: they can multiply TLC states. Start with `HoldFields` mutants and add a latch only when a real model or event-history obligation requires it. The `ProcessRegistry` and `TaskWorker` proofs are small enough to evaluate a latch later; `Publication` at 1,161,057 states should not receive new history variables without a measured budget.

### 4.4 Test harness integration

Move the common checks from `verification/tla/negative_control_stage13_test.go` and `nib/specgen/formal_worker_draining_test.go` into a small shared test helper (or keep the existing `runStage13TLC`/`assertStage13Violated` contract and have new tests call `specgen.RenderGuardMutant`). The helper should check:

- the mutation report has the expected `GuardID` and source location;
- the generated mutant contains the real action name and no synthetic `Mutant*` action;
- TLC exits nonzero and names the expected `Inv_*` or `Live_*` obligation;
- the shortest counterexample includes the real action and changes the held witness as expected.

Add a coverage manifest for formal controls: each `Inv_*` in `verification/tla/generated/*.tla` should have at least one declared guard-mutation test or an explicit waiver. This does not require every invariant to have a distinct mutant if one action mutation demonstrates several obligations, but it prevents new invariants from shipping without a sensitivity check.

## 5. Feasibility, Ergonomics, Migration Cost and Phased Rollout

### 5.1 Feasibility assessment

**Pillar 1 — feasible, highest leverage, medium effort.** The required control fields already exist in `RegistryCtrl`, `TaskCtrl`, and `WorkerStateCtrl`; the generator already receives `ctrl` and `domain` in every action and already computes projections (`actorspec.Eval`, `DomainResp`, `tlaPath`). The main work is changing domain signatures to take read-only views and moving shutdown/taint and drain authority out of domain-owned fields. The `ProcessRegistry` and `WorkerState` migrations are bounded. The `TaskActor` migration is larger because its rich `TaskRecord` is used by many domain functions and persistence tests; a staged view plus parity is appropriate.

**Pillar 2 — feasible, low TLC cost, low-to-medium effort.** `nib/specgen` already has `go/packages` parsing, an AST/IR pipeline, source locations for `GuardIR` and `StageIR`, and generated Go/TLA integration tests. Adding a `RefinementIR`, generated manifest, and `rapid` runner fits the architecture. The only new external dependency is test-only. The principal engineering task is extracting the generated control-transition branches into reusable helpers so properties assert the actual generated transition rather than a copied reimplementation.

**Pillar 3 — feasible, low-to-medium effort, bounded formal-CI cost.** `nib/specgen/gen_tla.go` already builds guards and next-state expressions in one producer. Replacing string-level mutant creation with a pre-render `RenderGuardMutant` is a local generator change. Existing negative controls provide an adoption path and a ready set of mutation targets. The CI cost is one additional TLC invocation per new negative control; use the existing pinned TLC runner and proof-cache discipline, and do not migrate every historical string mutation at once.

### 5.2 Recommended slices and estimates

The estimates below are order-of-magnitude engineering estimates, not measurements from a completed implementation. “LOC” includes tests and generated-code diffs but excludes generated TLA artifacts. “TLC impact” is evaluated against the current proof-lock state counts: `ProcessRegistry` 20,066, `Task` 1,174, `TaskWorker` 473, `TaskWorkerCluster` 137,837, `Merge` 185,500, and `Publication` 1,161,057 (`verification/tla/generated/proofs.lock.json`).

| Slice | Scope and primary files | Est. files / LOC | TLC state-space impact | CI runtime impact | Main risks and mitigations | Recommendation |
|---|---|---:|---|---|---|---|
| **S174-0** Guard identity + pre-render mutation API | Add guard IDs/control origins to `nib/specgen/ir.go`, `parser.go`, `gen_tla.go`; add `mutation.go` and unit tests; shared test assertions around `verification/tla` | 7–10 / 550–850 | None: no new TLA variables; do not emit IDs into generated TLA in this slice | +1–3 min unit tests; formal suite unchanged | Emitting IDs/comments changes artifact hashes; keep IDs in IR only. Unknown guard must fail closed. | **Adopt now** |
| **S174-1** Migrate existing negative controls | Replace synthetic `injectShutdownMutation` in `nib/specgen/formal_registry_shutdown_test.go`; replace regex helpers in `formal_worker_draining_test.go` and `gen_compose_task_worker_formal_test.go`; reuse `verification/tla` helpers where needed | 4–6 / 200–350 | None; same actions/models, different mutation construction | Formal TLC count unchanged; slightly faster/less flaky | Some real generated guards may expose a previously hidden self-erasing invariant; use `HoldFields` and investigate any new counterexample before changing the invariant. | **Adopt now** |
| **S174-2** Pillar 2 manifest and test harness | Add `RefinementIR` and `//sofa:refinement` parsing; generate test-only manifest/runner from `nib/specgen/gen_go.go`; add `pgregory.net/rapid` to `go.mod`/`go.sum`; add generator coverage tests | 6–9 / 700–1,100 | None: Go-only tests | +1–3 s to normal `go test` for an initial actor; scale with property count | Dependency policy and vacuous properties; pin the module, use witness counters, fail missing tests, and keep fuzz-only tests under `testing.F` | **Adopt now** |
| **S174-3** ProcessRegistry shutdown/taint authority | `contracts/actors/registry_spec.go`, `nib/actor/registry/types.go`, `nib/actor/registry/domain/{state,logic,scheduler}.go`, `nib/actor/gen/registry/{actor,logic}.go` or generated replacements, `nib/server/evacuation.go`, `internal/cli/workers_cmd.go`, web read projection and tests | 14–22 / 700–1,200 | Likely neutral (reuse existing `WorkerShuttingDown`); `ProcessRegistry` remains in the tens of thousands of states | Full formal re-run for affected `ProcessRegistry` / `TaskRegistryCluster` / `MergeRegistryCluster`; lock update | API/UI compatibility for `nib.system/shutting-down`, old `AllowSystemTaintMutation` callers, and persisted envelopes; use computed read projection, deprecate/write-translate, and add a load migration tolerance | **Adopt first in Pillar 1** |
| **S174-4** Task control views and staged gates | `contracts/actors/task_spec.go`, `nib/actor/gen/task/{logic,actor}.go`, `nib/actor/task/domain/{state,control,bind,terminal,start_execution}.go`, task/registry integration tests | 8–12 / 600–1,000 | Prefer no new variables; `Task` remains near 1,174 and composed `TaskRegistryCluster` near 637,150 | Formal re-run of Task and TaskRegistryCluster; lock update if guards change | Duplicated lifecycle fields are widely used; do not delete `TaskRecord.Status` in this slice. Land view/gate/parity first, then a separate cleanup. | **Adopt staged; defer full field deletion** |
| **S174-5** WorkerState control view and drain authority | `nib/contracts/workerstate/worker_state_spec.go`, `nib/worker/gen/workerstate/service.go`, `nib/worker/gen/workerstate/domain/{types,transitions,control,tx}.go`, generated machine tests | 7–11 / 450–750 | Neutral: keep `WorkerStateCtrl` shape; `TaskWorker` 473 and `TaskWorkerCluster` 137,837 should remain in range | Re-run `TaskWorker` and `TaskWorkerCluster`; lock update if action guards change | Domain tests assume `State.Draining`/`ProcessID`; introduce `WorkerStateControlView` with adapter aliases and migrate tests in the same slice | **Adopt after ProcessRegistry** |
| **S174-6** Refinement obligations for the three actors | New `*_refinement_test.go` files in `nib/actor/gen/registry`, `nib/actor/gen/task`, and `nib/worker/gen/workerstate`; generated manifests; no production behavior changes | 6–10 / 1,000–1,700 total (split per actor if review size matters) | None | +2–8 s normal unit CI depending on sample counts; formal CI unchanged | Properties can encode the same bug as the generator; use generated transition helpers from S174-2 and require independent witness/outcome coverage | **Adopt; split into 3 review slices** |
| **S174-7** Guard-mutation coverage gate | `scripts/verify-tla.sh`, `scripts/check-go-quality.go`, formal test manifest, baseline migration for `ProcessRegistry`/`TaskWorker`/`Task` controls; no production actor changes | 4–7 / 250–500 | None directly; extra TLC runs for controls | Add bounded formal-test time; estimate +2–10 min depending on which models are mutated; reuse cache | Do not put high-state `Publication` mutations in default PR gate until measured; allow per-invariant waivers with owner/reason | **Adopt for low/medium-state models; defer broad Publication mutation** |
| **S174-8** Merge/Publication assessment | Migrate only existing guard controls to the shared harness; document `MergeCtrl`/`PublicationCtrl` ownership inventory; no control-field move | 3–5 / 150–300 | None | No new proofs if existing controls are reused; otherwise one TLC run per model | `Publication` has 1,161,057 states; adding variables or many mutants would be expensive. Keep to harness adoption and defer ownership refactor. | **Defer ownership; adopt harness opportunistically** |

### 5.3 Recommended sequence and stopping points

1. **Phase A — make the current formal controls non-vacuous and reproducible (S174-0, S174-1).** This is the lowest-risk change with immediate value. Existing synthetic actions and regex mutators are replaced by `RenderGuardMutant`; all migration tests remain under `//go:build formal` and run through the same `nib/tlcrunner` path. No production actor behavior changes.
2. **Phase B — establish refinement obligations before moving authority (S174-2 and S174-6).** Add the `rapid` runner and write properties against the current seams. These properties become the safety net for the later refactors. Expect some properties to expose real domain/control drift; fix each with a minimal targeted gate or parity helper before continuing.
3. **Phase C — move the highest-risk authority out of domain data (S174-3, then S174-5).** ProcessRegistry shutdown/taint is first because `Taints` plus `TaintShuttingDown` is the concrete Issue #174 failure mode. WorkerState `Draining`/identity is second because it is small enough to validate the `ControlView` pattern cheaply. Update the read projection and compatibility adapters in the same slice as the persistence change.
4. **Phase D — stage TaskActor control ownership (S174-4).** Add generated views, preflight gates, and parity while leaving the rich record intact. Treat removal of duplicated `TaskRecord.Status`/projection fields as a follow-up after the generated transition helpers have been used by property tests for at least one release cycle.
5. **Phase E — tighten the proof gate (S174-7) and assess Merge/Publication (S174-8).** Add the invariant-to-mutant coverage manifest. Run the full formal workflow, update `verification/tla/generated/proofs.lock.json` only for intentional semantic changes, and keep high-state `Publication` mutations opt-in until measured.

### 5.4 Migration guardrails

- **Do not add TLA+ state just to make the Go migration easier.** Pillar 1 reuses existing finite fields; Pillar 2 adds no TLA+ state. Add a history latch only when a real historical obligation cannot be expressed with the existing variables, and measure the state count before merging.
- **Separate semantic TLA changes from proof-lock churn.** `verification/tla/generated/proofs.lock.json` is checked by `scripts/check-go-quality.go` and the formal workflow (`scripts/verify-tla.sh`). Each slice that changes generated TLA must re-render and re-run the affected models; do not hand-edit generated artifacts.
- **Keep wire compatibility through read projections.** `nib.server` consumers and `web/src/views/WorkersView.vue` currently display the shutdown marker as a taint. The server can continue to return it as a computed field while the actor stores the authority in `RegistryCtrl.WorkerShuttingDown`. Add an explicit deprecation window for `AllowSystemTaintMutation`; new writes use the control action.
- **Treat the domain as pure but not trusted.** The domain remains the right place for complex matching, resource scoring, taint normalization, decision payloads, and bitemporal ledger logic. The refinement harness verifies its finite projection; it does not try to move that rich logic into TLA+.
- **Measure CI cost before broadening the formal gate.** Existing `//go:build formal` suites run through `scripts/verify-tla.sh` and the formal workflow; the high state counts in `Publication` and `TaskRegistryCluster` mean that adding many mutants can dominate PR time. Start with `ProcessRegistry`, `Task`, and `TaskWorker`, where the state counts are small and the Issue #174 evidence is strongest.

## 6. Decision

Adopt Issue #174 as a compositional-refinement program, not as a single large refactor:

- **Yes** to generated control views and hard gates for system lifecycle authority, beginning with `ProcessRegistry` shutdown/taints and `WorkerState` draining/identity.
- **Yes** to `pgregory.net/rapid`-based refinement obligations for every `actorspec.Eval` action that maps rich domain data to `Ctrl`, with explicit waivers and non-vacuous witness checks.
- **Yes** to a pre-render, guard-ID-based mutation API with mutant-only frame shadowing; migrate existing synthetic/regex controls and add an invariant sensitivity manifest.
- **Conditional** for `TaskActor`: adopt views, preflight gates, and generated parity now; defer deletion of rich lifecycle duplicates until callers and persisted-state tests are migrated.
- **Defer** full control-ownership refactors for `MergeActor` and `PublicationActor`; adopt the shared mutation/refinement conventions where they reduce existing proof drift, but do not add state variables to the 1,161,057-state `Publication` model without a measured TLC budget.

The main outcome is a stronger separation of concerns: TLC continues to exhaust finite interleavings, while generated hard gates make control authority structural and fast property tests make the `Domain -> Ctrl` refinement obligation explicit, executable, and cheap to change.
