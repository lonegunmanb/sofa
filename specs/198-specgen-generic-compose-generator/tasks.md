# Tasks - Slice 198

## Phase 1 - Red tests and fixtures

- [x] T001 Create self-contained `nib/specgen/testdata/merge_registry`,
      `task_registry` and `controller_task` declarations and participant stubs.
- [x] T002 Add `nib/specgen/gen_compose_test.go` with:
      merge golden-byte comparison, task-registry IR/render assertions,
      controller-task clock/16-action assertions, and fail-closed drift cases.
- [x] T003 Run `go test ./nib/specgen/...` and confirm the new-pattern tests fail
      because the generator is still merge-only.

## Phase 2 - Generic compose topology

- [x] T004 Add `ComposePattern`, `ComposeClock`, `ComposeChannel`,
      `ComposeTopology` and the pattern registry to `gen_compose.go`.
- [x] T005 Implement `(*ComposeUnit).topology()` (participants, channels,
      projection, reply domains, ticket claims, clock, invariants, properties)
      and name/pattern resolution.
- [x] T006 Implement pattern-driven validation preserving the existing merge
      diagnostics, plus clock, outbox and projection checks for the new
      patterns.
- [x] T007 Implement generic replacement/config rendering and select the
      pattern template in `GenerateCompose`.

## Phase 3 - Templates

- [x] T008 Parameterise the merge template's actor/outbox/result/notice names
      without changing the merge bytes.
- [x] T009 Add the deterministic `TaskRegistryCluster` template with the four
      ClosedClaims invariants/property.
- [x] T010 Add the clocked `ControllerTask` template with exactly 16 actions and
      the two terminal safety invariants.

## Phase 4 - Parser and compatibility

- [x] T011 Parse optional `pattern=`, `//tla:logical_clock`,
      `//tla:invariant` and `//tla:property`; route `validate()` through the
      topology validator.
- [x] T012 Run `go test ./nib/specgen/... ./internal/specgen/... -count=1`.
- [x] T013 Regenerate `MergeRegistryCluster` with `cmd/sofa-spec-gen` into a temp
      directory and `cmp` both files against the committed artifacts.

## Phase 5 - Gates and delivery

- [x] T014 Run `gofmt -l` on touched Go files, `go vet ./...`,
      `go run ./cmd/nibboundary ./nib/...` and `golangci-lint`.
- [x] T015 Run `go run ./scripts/check-go-quality.go` to completion.
- [x] T016 Verify forbidden/parallel-owned paths are untouched and write
      `/.sofa/artifacts/summary.md`.
- [x] T017 Tick every task above in this file.

## Phase 6 - QC round 1 repairs

- [x] T018 Resolve compose receiver identifiers to declared participant Actor
      types and reject reversed RPC/outbox edges against the selected pattern.
- [x] T019 Validate the logical clock name as a non-colliding TLA+ identifier
      and reject a bound that excludes the initial value `0`.
- [x] T020 Merge mandatory pattern obligations with custom cfg directives and
      reject operators the emitted module does not define.
- [x] T021 Split the task's local queue from the registry reservation and test
      ordinary release, early reservation close and queued cancellation.
- [x] T022 Require durable upper-controller adoption before ACK, add the
      first-admission deadline guard, restore lost notices on recovery, and make
      the result horizon reachable.
- [x] T023 Bind the merge template's lane/result/notice names and transient
      channel policies to pattern data without changing merge golden bytes.
- [x] T024 Re-run focused, compatibility, formal-tag compilation and full
      quality gates; update the summary evidence.

## Phase 7 - QC round 2 repairs

- [x] T025 Re-verify QC-001/QC-002/QC-003 against the real
      `cmd/sofa-spec-gen` CLI: reversed ControllerTask outbox, `name=phase
      max=-1` clock, and a missing custom obligation are all rejected.
- [x] T026 Add `issued` and `release_acked` to the clock-free TaskRegistry
      model, make a late duplicate `ClaimSlot` replay reachable after normal
      release, and strengthen the closure/no-reacquisition invariants so a
      missing normal-release tombstone is observable.
- [x] T027 Expire unacked ControllerTask receipts at `ResultHorizon` by clearing
      the receipt, notice and adoption and recording `RESULT_UNKNOWN`, while
      retaining the receipt across `SubmitDeadline` and keeping adoption before
      ACK.
- [x] T028 Re-run gofmt, focused and compatibility tests, full quality gate and
      formal-tag compilation; update `summary.md` and the declared artifact.

## Phase 8 - QC round 3 repairs

- [x] T029 Re-verify QC-001/QC-002 through the real `sofa-spec-gen` CLI: a
      reversed ControllerTask outbox and `name=phase max=-1` both fail closed.
- [x] T030 Validate the module name as a legal TLA+ identifier and reject
      model sets/bounds that shadow a generated template symbol (`Init`).
- [x] T031 Validate every cfg obligation by definition shape: reject missing,
      parameterized, action-formula, numerical/set/bound definitions, so a
      custom invariant can actually run under TLC.
- [x] T032 Separate the upper controller's knowledge (`status`) from the lower
      task lifecycle (`task_state`), retire the live record on completion while
      retaining the terminal receipt, and make recovery/reauthorization consult
      that receipt plus the 7-day horizon.
- [x] T033 Preserve an already adopted upper-controller result when the lower
      receipt expires, while still recording `RESULT_UNKNOWN` for an unadopted
      result.
- [x] T034 Carry the selected worker through `TaskAcceptGrant(c, w)` so distinct
      workers are representable and the unique-lease invariant is falsifiable.
- [x] T035 Add regression coverage for all round-3 findings and re-run focused,
      compatibility, formal/chaos compilation and the full quality gate.

## Phase 9 - QC round 4 repairs

- [x] T036 Add `ControllerLoseTerminalReceipt` as a stated fault transition
      outside the verified 16-action `Next`, plus `ControllerFaultyNext` /
      `ControllerFaultySpec`, so the lost-receipt trace reaches `UNKNOWN`,
      reauthorizes the completed task and falsifies the duplicate-execution
      invariant.
- [x] T037 Replace the scalar `reserved_worker` lane with claim+worker
      reservation records and make `NetworkDuplicateClaim` able to produce
      competing reservations for one claim on distinct workers.
- [x] T038 Keep `TaskAcceptGrant`'s `LeaseOf(c) = {}` guard as the single-live-
      lease enforcement point and add `FaultyTaskAcceptGrant` /
      `ClusterFaultySpec` as the guard-removal negative control.
- [x] T039 Extend the controller and task-registry regression tests for the
      two negative controls and the competing-reservation trace.
- [x] T040 Re-run focused and compatibility tests, formal/chaos compilation,
      merge golden `cmp`, and the full `go run ./scripts/check-go-quality.go`
      gate; refresh the summary and declared artifact.

## Phase 10 - QC round 5 repair

- [x] T041 Reject reserved TLA+ keywords as the logical clock name before
      rendering, and add a fail-closed regression for `name=IF` using the
      ControllerTask fixture.
- [x] T042 Re-run focused and compatibility tests, formal/chaos compilation,
      merge golden comparison and the full `go run ./scripts/check-go-quality.go`
      gate.
- [x] T043 Refresh `summary.md` and `/.sofa/artifacts/summary.md` with the
      QC-015 CLI evidence.
