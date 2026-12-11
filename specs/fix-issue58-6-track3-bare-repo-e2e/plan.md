# Implementation Plan — Issue #58 Track 3d

## Constitution Check

- **Spec-First**: this directory defines the slice before implementation.
- **TDD**: the real-bare-repo integration test is authored first and must fail for any missing
  behaviour before a production fix is written.
- **Pure core & real boundaries**: Git ref semantics run against a real local bare repository and
  the real `git.CLIAdapter`; only Actor mesh boundaries are in-process fakes/direct adapters.
- **Runtime enforcement**: promotion gating, stale-epoch fencing, merge SHA verification and
  cleanup are proven through the RunActor/MergeActor state paths, not prose assertions.
- **Surgical scope**: no suspended Track A IM types, no `wontonsched`, no unrelated Actor changes.

## Technical Approach

1. **Fixtures** (`internal/actor/run/track3d_bare_repo_integration_test.go`, `//go:build integration`)
   - Reuse `initBareRepoForRunIT` for a real bare remote with `main`.
   - Build a two-node plan: `worker.impl` → `merge.integrate`.
   - Use the existing `runHarness` with a real `git.CLIAdapter`, a real `DefaultTaskDispatcher`, and
     a callback invoker wrapper that drops exactly the first `PUBLISH_WORK_PROMOTION` result.
2. **Red path**
   - Create `W1` from `main` (not from a prior worker tip) and push it to
     `sofa/candidate/<run>/worker.impl/e1`.
   - Report Epoch 1 success with the candidate branch in `RegisteredBranches`.
   - Pump reconcile and wait until the shared work ref really contains `W1` while the actor still
     believes the promotion is in flight (callback dropped).
3. **Epoch take-over**
   - Deliver a real `MERGE_REWORK_SOURCE` notification for `worker.impl@1`; the RunActor persists the
     rework guard and advances the source to Epoch 2 through the node controller.
   - Create `W2` from `main` (sibling of `W1`) and push it to
     `sofa/candidate/<run>/worker.impl/e2` plus a checkpoint ref.
   - Report Epoch 2 success, then replay the late Epoch 1 candidate push + result report; assert the
     RunActor returns `StaleEpoch` and keeps Epoch 2.
4. **Promotion reconciliation**
   - Advance the test clock past the in-flight grace, pump reconcile so the actor runs
     `BRANCH_CONTAINS` against the real remote and folds `W1`, then pump again so it promotes `W2`
     as a force-with-lease move from `W1`.
5. **Real merge**
   - Wire a direct `gen/merge` `MergeActor` behind the harness `MergeController` adapter.
   - When the merge worker dispatcher sees the Epoch 2 candidate, run the real
     `runner.ExecuteMergeCandidate` with the real `git.CLIAdapter` and report the outcome back to the
     MergeActor, which notifies the RunActor.
6. **Assertions**
   - Ref coexistence, strict `W2` work tip, integrated tree equality with `W2`, no `W1` file/ancestry.
   - Synchronous `DeleteRun` then `for-each-ref` over all four managed prefixes is empty.

## Risks / Mitigations

- **Lost callback simulation must be real**: the dispatcher executes the real
  `AnchorBranchAtCommit`, then the invoker wrapper returns without forwarding the result.
- **Clock-dependent grace**: use the harness `testClock` and advance it past `gitOpInFlightGrace`
  instead of sleeping.
- **Merge actor coupling**: use the generated `internal/actor/gen/merge` actor with direct,
  in-process boundaries; never touch `wontonsched` or IM types.
- **Cleanup completeness**: ensure every managed ref created by the fixture was first registered in
  the Run ledger (candidates/checkpoints through node-event `RegisteredBranches`, work/merge/anchor
  through the normal RunActor registration path).

## Verification

- `go test -tags integration ./internal/actor/run -run Track3D -count=1`
- `go run ./cmd/hookspurity ./internal/actor/...`
- `go run ./cmd/sofa-spec-gen --spec contracts/actors/merge_spec.go --spec contracts/actors/registry_spec.go --compose contracts/actors/merge_registry_compose.go --check`
- `go run ./scripts/check-go-quality.go`
