# Implementation Plan - Slice 198

## Approach

1. **Red first.** Add `nib/specgen/gen_compose_test.go` fixtures and tests for
   (a) a self-contained copy of the existing merge declaration compared against
   golden `.tla`/`.cfg` bytes, (b) a `task_registry` declaration, (c) a
   `controller_task` declaration with a logical clock, and (d) fail-closed
   pattern/clock/wiring drift. Run them and confirm the new-pattern tests fail
   because the generator only knows the merge skeleton.
2. **Generic IR.** Add to `nib/specgen/gen_compose.go`:
   - `ComposePattern` (`merge_registry`, `task_registry`, `controller_task`);
   - `ComposeTopology` with participants, typed channels (RPC + outbox),
     projection/bounds, reply domains, ticket claims, optional `ComposeClock`,
     invariants and properties;
   - a pattern registry that carries each template, required/allowed ops,
     model-set/bound requirements, outbox requirements, clock policy and
     default cfg obligations;
   - `(*ComposeUnit).topology()`, pattern resolution, validation and rendering.
3. **Parser.** Extend `nib/specgen/compose.go` with optional `pattern=`,
   `//tla:logical_clock`, `//tla:invariant` and `//tla:property` parsing, and
   route `validate()` through the topology validator. Keep the merge
   diagnostics' wording unchanged.
4. **Templates.** In `nib/specgen/gen_compose_template.go`:
   - parameterise the merge template's actor/outbox/op names with replacements
     that reproduce the current bytes;
   - add `taskRegistryModuleTemplate` (deterministic ClosedClaims model);
   - add `controllerTaskModuleTemplate` (16 actions + discrete clock).
5. **Render.** `GenerateCompose` builds the topology, validates it, selects the
   pattern template, substitutes the generic + pattern-specific placeholders,
   and renders the config from the topology's invariants/properties.
6. **Backwards compatibility.** Regenerate the real `MergeRegistryCluster`
   through `cmd/sofa-spec-gen` into a temp directory and `cmp` it against the
   committed `.tla`/`.cfg`; run the existing `internal/specgen` tests.
7. **Gates.** `gofmt`, targeted tests, `go run ./cmd/nibboundary ./nib/...`,
   `go vet ./...`, `golangci-lint`, and finally
   `go run ./scripts/check-go-quality.go`.

## Files

- Modify: `nib/specgen/gen_compose.go`
- Modify: `nib/specgen/gen_compose_template.go`
- Modify: `nib/specgen/compose.go` (declaration IR parsing/validation)
- Create: `nib/specgen/gen_compose_test.go`
- Create: `nib/specgen/testdata/merge_registry/*` (self-contained merge fixture
  plus golden `.tla`/`.cfg`)
- Create: `nib/specgen/testdata/task_registry/*`
- Create: `nib/specgen/testdata/controller_task/*`
- Create: `specs/198-specgen-generic-compose-generator/{spec,plan,tasks}.md`
- Write: `/.sofa/artifacts/summary.md`

## Risks and mitigations

- **Merge drift.** The merge template remains the same text apart from
  placeholders whose merge values are identical. A golden-byte test and an
  explicit `cmp` against the committed artifact catch any drift.
- **TLA validity of new templates.** The templates are finite, fully guarded
  state machines using only `Naturals`, `Sequences`, `FiniteSets`; containerised
  TLC runs belong to Slice 204, but the static variable/action completeness
  checks in this slice catch unconstrained lanes.
- **Complexity gates.** Logic is split into small helpers; no `//nolint` is
  added.
- **Parallel sibling isolation.** Only `nib/specgen/**`, optional
  `cmd/sofa-spec-gen/**`, and `specs/198-*/**` are written.

## QC round 1 repair plan

1. Resolve compose-function receiver identifiers to the declared participant
   `//sofa:actor` types and validate every RPC/outbox direction against the
   selected pattern, including merge transient-error policy.
2. Make the clock name a non-colliding TLA+ identifier and require its bound to
   contain the initial value `0`.
3. Merge the pattern's mandatory cfg obligations with custom directives and
   reject any operator the rendered module does not define.
4. Separate the task's local queue from the registry reservation; model ordinary
   lease release, early reservation close and queued cancellation explicitly.
5. Add a durable upper-controller adoption lane, make it a prerequisite of ACK,
   guard original first admission with `SubmitDeadline`, restore lost notices on
   recovery, and raise the controller fixture clock to `ResultHorizon`.
6. Replace the merge template's hard-coded lane/result/notice names with
   pattern-data placeholders while retaining byte-identical merge output.

## QC round 2 repair plan

1. Re-check the round-1 endpoint, clock and obligation rejections through the
   real CLI, and extend the clock guard to the module name and extended TLA+
   modules.
2. Record `issued` and `release_acked` in the clock-free TaskRegistry model,
   expose a post-normal-release duplicate `ClaimSlot`, and require the release
   tombstone in both the closure and no-reacquisition invariants.
3. Expire an unacked ControllerTask receipt and notice at `ResultHorizon`,
   keep the receipt through `SubmitDeadline`, and guard delivery/ACK so
   recovery cannot adopt an expired result. (Round 3 refines this: adoption of
   an already persisted upper result is preserved rather than erased.)

## QC round 3 repair plan

1. Validate `//sofa:compose name=` as a legal TLA+ module identifier and reject
   model sets/bounds that shadow a template-generated symbol such as `Init`.
2. Replace the "operator exists" obligation check with a definition-shape
   check: reject parameterized operators, action formulas with primed lanes,
   numbers, sets, records and model bounds as cfg invariants/properties.
3. Split the ControllerTask model into upper knowledge (`status`) and lower
   lifecycle (`task_state`). Completion retires the live record but retains the
   terminal receipt; recovery and reauthorization consult that receipt and the
   `ResultHorizon` window, making the duplicate-execution invariant falsifiable.
4. On receipt expiry, keep an already adopted result known and `DONE`; only an
   unadopted result moves to `RESULT_UNKNOWN`.
5. Carry the selected worker in `TaskAcceptGrant(c, w)` so two grants for one
   claim on distinct workers are representable and the unique-lease invariant
   is not true by construction.

## QC round 4 repair plan

1. Keep all 16 verified ControllerTask actions unchanged, and add a stated
   fault model outside `Next`: `ControllerLoseTerminalReceipt` clears a
   completed task's retained receipt inside the 7-day window, while the
   `ControllerFaultySpec` trace recovers as `UNKNOWN`, reauthorizes and executes
   the task twice. This makes `ClusterInv_NoDuplicateExecutionOnReauthorization`
   falsifiable on the documented lost-receipt failure.
2. Replace the scalar `reserved_worker` lane with a set of claim+worker
   reservation records. `NetworkDuplicateClaim` can create competing
   reservations on distinct workers, and `TaskAcceptGrant`'s
   `LeaseOf(c) = {}` guard is the only single-live-lease enforcement point.
3. Add `FaultyTaskAcceptGrant`, `ClusterFaultyNext` and `ClusterFaultySpec` as a
   guard-removal negative control for `ClusterInv_UniqueLease`; keep the fault
   actions out of the verified `Next`/`Spec` and out of the generated `.cfg`.
