# Implementation Plan — Issue #61 Slice 3

## 1. Approach

1. Add a production `Controller` in `internal/actor/gen/publication` that owns a
   `PublicationActor` with a scoped state manager, records the concrete SHA for every
   modeled candidate, and exposes one idempotent `Ensure` operation. Its Git effect only
   verifies/pushes the stored candidate; every decision is a generated actor call.
2. Add `RunOptions.PublicationFactory` and a durable `PublicationPending` record on
   `nodeStateRecord`. Successful worker-like nodes stay eligible-but-gated until the
   controller confirms and releases. `Reconcile` retries pending publications.
3. Add explicit idempotent `RunActor.OnPublicationConfirmed` /
   `OnPublicationReleased` entrypoints and gate `isLocalDepSucceeded`,
   `collectMergeCandidateSources`, module children, and `allDAGNodesSucceeded`.
4. Thread `CandidateCommitSHA` through the Merge DTO chain.
5. Add an optional `git.ExpectedVersionIntegrator` implemented by `CLIAdapter`; fetch the
   candidate once, verify the SHA, and integrate the fetched object. `ExecuteMergeCandidate`
   uses it whenever `CandidateCommitSHA` is set.
6. Add a controllable fake Git adapter mode for fault tests and a real bare-repo E2E.

## 2. Files

| File | Change |
| --- | --- |
| `internal/actor/gen/publication/production.go` | Production controller, scoped state manager, model/SHA mapping, Git effect. |
| `internal/actor/gen/publication/actor.go` | Expose outgoing transform and keep the adapter thin. |
| `internal/actor/run/publication.go` | RunActor publication factory, pending records, retry/confirmation gate. |
| `internal/actor/run/run_actor.go` | Success-path publication request, gates, callbacks, reconcile retry. |
| `internal/actor/run/types.go`, `internal/actor/run/run_actor.go` | Pass `CandidateCommitSHA` into Merge enqueue. |
| `internal/actor/merge/types.go` | Add `CandidateCommitSHA` to request/ticket. |
| `internal/actor/gen/merge/actor.go` | Copy `CandidateCommitSHA` into tickets and worker dispatch. |
| `internal/worker/daemon/daemon.go`, `internal/worker/runner/types.go` | Thread the expected SHA. |
| `internal/worker/runner/merge_primitive.go` | Verify via the optional integrator. |
| `internal/git/adapter.go`, `internal/git/cli.go` | Optional `IntegrateCandidateAt` and fetched-SHA verification. |
| `internal/cli/server_cmd.go` | Inject the production publication factory. |
| Tests | Controller fault tests, RunActor restart/duplicate tests, Merge mismatch test, bare-repo E2E. |

## 3. Test Strategy (Red → Green → Refactor)

- **Red**: author the scenario tests and the bare-repo E2E against the new entrypoints
  before the controller/fields exist, confirming compile/assertion failure.
- **Green**: implement the controller, RunActor gate, and Merge SHA verification with the
  minimum code that satisfies the tests.
- **Refactor**: keep one scoped-state mapping helper, one publication-eligibility helper,
  and one idempotent release application path; no duplicated gating logic.

## 4. Verification

- `go run ./cmd/hookspurity ./internal/actor/...`
- `go run ./cmd/sofa-spec-gen --spec contracts/actors/merge_spec.go --spec contracts/actors/registry_spec.go --spec contracts/actors/publication_spec.go --compose contracts/actors/merge_registry_compose.go --check`
- `go run ./scripts/check-go-quality.go`

## 5. Scope & Safety

Only Issue #61 Slice 3 code is touched. The generated publication actor, contract, TLA
artifacts, other actors, `wontonsched`, and suspended Stage 7 Track A are left intact.
