# Feature Specification: Fix `Merge.tla` state-space explosion, `ProcessRegistry.tla` liveness violation and the single-threaded TLC runner (Issue #49)

**Feature Directory**: `specs/fix-issue49-tla-state-space-and-tlc/`

**Issue**: GitHub Issue #49 — `bug(specgen,tlcrunner,actors): fix Merge.tla state-space explosion,
ProcessRegistry.tla liveness violation, and single-threaded TLC runner`

## Problem

`.github/workflows/formal-actor-specs.yml` had to be restricted to `workflow_dispatch` because the
committed models could not be proven on CI:

1. `Merge.tla` never converged — it exceeded the 45-minute CI timeout past 1.1M states.
2. `ProcessRegistry.tla` reported a temporal counter-example for `Live_ClaimSlotProgress`.
3. The TLC invocation was single-threaded, unbounded in JVM heap, and re-ran liveness checks while
   the BFS frontier was still expanding.

Root causes established by the investigation recorded in Issue #49:

- `Runner.Verify` never passed `-workers`, `-Xmx` or `-lncheck final` to `tlc2.TLC`.
- `gen_tla.go` emitted `UNCHANGED sf_*_arg*` on the transition back to `pc' = "IDLE"`, so the three
  idle `SingleFlight` loops in the merge projection multiplied every business state by the
  cartesian product of their stale `PinID` slots.
- `merge_spec.go` emitted outbox messages / reminders / `TicketRuns` writes on non-deterministic TLA
  domain verdicts without first checking `ctrl.InFlight == req.TicketID` or
  `SeqHas(ctrl.Queue, req.TicketID)` (ghost messages), and the model bounds were too large.
- `OnClaimSlot` / `OnReportProbeResults` were wrongly declared `s.SingleFlight()` even though they
  have zero `Effects` cut points and zero `WakeSelf` source. In TLA+ the `Stage0_*` gate can never be
  opened, so both actions were dead code (making `Live_*Progress` unsatisfiable); in Go the generated
  `sfRunning_ClaimSlot` coalescer returned `*new(*ClaimSlotResp)` — i.e. `(nil, nil)` — and silently
  dropped a concurrent lease request.
- `renderSpec()` attached `WF_vars` to external inbound RPCs, which made the drain liveness property
  vacuously true and cost roughly an order of magnitude in TLC runtime.
- `composeModuleTemplate` declared `VARIABLES` after helper operators that reference `worker_status`
  and `rpc_inflight`, so `MergeRegistryCluster.tla` failed in SANY with three `Unknown operator`s.

## Requirements

- **FR-1** `tlcrunner.Runner.Verify` MUST invoke `tlc2.TLC` with `-workers <n>` (default `auto`), an
  explicit `-Xmx<heap>` (default `4g`) and `-lncheck final`; `Runner.MaxHeap` / `Runner.Workers`
  MUST override the defaults when non-empty, and every new flag MUST precede `-deadlock`.
- **FR-2** The TLA backend MUST reset a `SingleFlight` method's own `sf_*_arg*` slots to `"none"`
  when the transition returns to `pc' = "IDLE"`, instead of leaving stale `PinID` values reachable.
- **FR-3** `MaxOutbox` MUST be overridable with `//tla:bound MaxOutbox = N`, MUST default to `3` when
  undeclared, and MUST be emitted exactly once (no duplicate operator definition).
- **FR-4** `WF_vars` MUST be emitted only for `SingleFlight` Stage0/Resume pairs and for
  reminder-driven actions; external inbound RPCs MUST stay unconstrained.
- **FR-5** The compose template MUST declare `VARIABLES` and `vars` before any operator that
  references a state variable.
- **FR-6** `contracts/actors/merge_spec.go` MUST bound its model with `MaxOutbox = 1`, `MaxEpoch = 1`,
  `MaxLatestEpoch = 1`, `MaxFaults = 1` while preserving every failure/retry/cancel interleaving.
- **FR-7** Every merge ghost effect MUST be gated by a *plain* `if` guard (`ctrl.InFlight ==
  req.TicketID` or `SeqHas(ctrl.Queue, req.TicketID)`) — never `BranchRequire` — on `OnLaunchClaimed`
  (`MergeLaunchNoDispatcher`), `OnAdmitTicket` (accepted path), `OnReportCandidateResult`
  (`MergeReportSettled`), `OnCancelByRun` (queued + in-flight) and `OnWorkerDead`
  (`MergeWorkerDeadRequeued`). `OnCancelByRun` MUST also clear `TicketRuns`, and `OnTryDispatch`'s
  `MergeClaimSaturated` branch MUST re-wake `TryDispatch` when the queue is still non-empty.
- **FR-8** `OnClaimSlot` and `OnReportProbeResults` MUST NOT be `SingleFlight` (no `s.SingleFlight()`,
  no `PinID`) so both regress to the standard `turnMu`-serialised inbound RPC.
- **FR-9** `SetPeek`-derived writes in the registry MUST be guarded by `SetLen(...) > 0`, and
  `ProbeHealed` MUST additionally require `0 < ctrl.WorkerMaxSlots[workerID]`;
  `ClaimIdempotent` MUST distinguish an already-held lease from a first grant.
- **FR-10** `ProbeStale` and `SweepSkipped` MUST be no-ops so they can never corrupt `ClaimWorker`
  or reset `DrainPhase` to `"IDLE"` while `DrainActive` is true (`Inv_ConsistentDrainState`).
- **FR-11** `contracts/actors/registry_spec.go` MUST bound its model to `1` everywhere while keeping
  the two-worker / two-lease-key competition topology.
- **FR-12** `.github/workflows/formal-actor-specs.yml` MUST restore the `push` (`main`) and
  `pull_request` path triggers.
- **FR-13** The committed `internal/actor/gen/{merge,registry}` code and
  `verification/tla/generated/*.{tla,cfg}` MUST be regenerated from the fixed contracts, and
  `verification/tla/generated/proofs.lock.json` MUST be stamped with the real `distinct_states`.
- **FR-14** Existing tests that encoded the pre-fix placeholders MUST be updated: the two
  `assert.Zero(DistinctStates)` ledger assertions become `assert.Positive`, the merge formal test uses
  `tlcrunner.CheckModelDrift` (it builds 2 of the 3 locked models), and the container-argument test
  expects the new flags.
- **FR-15** New Tier-1 regressions MUST cover FR-2, FR-3, FR-4, FR-5, FR-8, FR-9 and FR-10.

## Acceptance evidence

TLC was executed directly on the pinned `tla2tools.jar`
(sha256 `d532ba31aafe17afba1130f92410d9257454ff7393d1eb2fe032f0c07f352da5`) with exactly the flags the
runner now builds (`-workers auto -lncheck final -Xmx4g`), because the worker sandbox has no container
runtime for the containerised `--verify` path:

| Model | Exit | Generated | `distinct_states` | Depth | `artifact_sha256` |
| :--- | ---: | ---: | ---: | ---: | :--- |
| `Merge` | 0 | 2,229,385 | **86,952** | 23 | `c905e9f99147ba05d3984469f97e4dab1cdb3a6f60a124d7bd9052e07ade725a` |
| `ProcessRegistry` | 0 | 3,770,329 | **85,140** | 14 | `2de41010039fa3885493236def45c5c93f3334e2022af44c441aa01488091939` |
| `MergeRegistryCluster` | 0 | 1,606 | **546** | 22 | `4278ef0eab24d91d7d374b92231261a10a91e33e7bf678bce06b0184e2b1ea80` |

All three `distinct_states` counts and all three `artifact_sha256` values equal the reference values
published in Issue #49, i.e. the regenerated artifacts are byte-identical to the reviewed reference.

Tier 1: `internal/specgen/issue49_regression_test.go` (4 tests) and
`internal/actor/gen/registry/issue49_regression_test.go` (2 tests) fail against the pre-fix code and
pass after it.

## Out of scope

- No change to `internal/tlcrunner`'s container-runtime detection, mount layout or lock schema.
- No change to the scheduler, HCL schema, sandbox, harness, session or worker runner.
- No Stage 7 Track A (IM gateway `082`–`093`) coupling.
- No fix for the pre-existing `TestGeneratedMergeActor_SerialDispatchAndDeduplication` flake, which
  reproduces at baseline `5ff3154` without these changes (documented in `summary.md`).
