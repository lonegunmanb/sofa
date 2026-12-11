# Issue #58 Track 3d — Late Epoch 1, Lost Promote Callback, Epoch 2 Completion & Cleanup E2E

## Problem

Track 3c introduced the independent `sofa/candidate/<run>/<node>/e<epoch>` namespace and the
serialized shared-work-ref promotion barrier. Its unit tests prove each piece in isolation, but no
single integration test proves the end-to-end fault interleaving that originally motivated Issue #58:

1. an Epoch 1 worker publishes `W1` to its candidate ref while the first promotion of the shared
   `sofa/work/<run>/<node>` ref loses its callback (the remote push landed, the actor never saw it);
2. the node reworks/timeouts into Epoch 2, publishes `W2` to its own candidate ref, and reports
   completion while the stalled Epoch 1 resumes and replays its late candidate push + result;
3. `RunActor` reconciles the lost promotion, promotes Epoch 2's `W2`, and hands the candidate to
   `MergeActor`, which integrates it into the target branch;
4. `DeleteRun` removes every managed ref.

Without this test, a regression in promotion reconciliation, candidate ownership, merge SHA
plumbing, or cleanup can pass the per-layer unit suites while still leaving a stale `W1` on the
shared ref, leaking `W1` into the integrated target, or orphaning candidate/checkpoint/anchor refs.

## User Scenarios

### US-1 — Lost promotion callback converges to the authoritative epoch

An Epoch 1 worker reports success at `W1`. The RunActor launches the shared-ref promotion, the real
bare-repo push succeeds, but the `OnGitTaskResult` callback is intentionally dropped. The RunActor
must not mistake this for a promoted ref: downstream merge enqueue stays gated until a later
reconcile resolves the remote tip via `ls-remote`.

### US-2 — Epoch 2 wins while late Epoch 1 is fenced

The merge rework advances the source node to Epoch 2. The Epoch 2 worker reports `W2` and its
candidate ref. The stalled Epoch 1 then performs its late candidate push and result report; the
RunActor must reject the stale epoch without changing the authoritative commit, promoted ref, or
downstream merge input.

### US-3 — Merge integrates exactly W2 and cleanup is total

After the promotion barrier confirms `W2` on `sofa/work/<run>/<node>`, `RunActor` enqueues the
Epoch 2 candidate to `MergeActor`. The real integration path (`ExecuteMergeCandidate` →
`IntegrateCandidate`) must integrate `W2` only. `DeleteRun` must then remove every
`sofa/work/`, `sofa/ckpt/`, `sofa/base/` and `sofa/candidate/` ref owned by the Run.

## Functional Requirements

- **R1** The integration test runs against a real local bare Git repository and the real CLI Git
  adapter; it may fake Actor/mesh boundaries but MUST NOT fake Git repo/ref semantics.
- **R2** The fixture must create a genuinely lost promotion callback: the first
  `PUBLISH_WORK_PROMOTION` push must reach the bare repo while its result callback is discarded.
- **R3** Epoch 1's late candidate push and result report must be replayed after Epoch 2 is
  authoritative; the RunActor must answer with a stale-epoch rejection and keep `W2` authoritative.
- **R4** The shared work ref `refs/heads/sofa/work/<run>/<node>` must be strictly `W2` after
  reconciliation and promotion; it must never be advanced by the stale Epoch 1 replay.
- **R5** The candidate refs `e1`, `e2` and the shared work ref must coexist in the same bare repo
  without any Git directory/file ref lock conflict.
- **R6** `MergeActor` → `ExecuteMergeCandidate` → `IntegrateCandidate` must receive
  `CandidateCommitSHA == W2` and integrate a tree identical to `W2`, with zero `W1` content or
  ancestry on the target branch.
- **R7** `DeleteRun` must delete all `sofa/work/`, `sofa/ckpt/`, `sofa/base/` and
  `sofa/candidate/` refs owned by the Run, leaving zero orphan managed refs and preserving sources.
- **R8** No production change to suspended Stage 7 Track A IM types, `internal/third_party/wontonsched`,
  or unrelated actors. Any production fix discovered by the test must be minimal and scoped to the
  Issue #58 Track 3 promotion/candidate/cleanup path.
- **R9** `go run ./cmd/hookspurity ./internal/actor/...`,
  `go run ./cmd/sofa-spec-gen --spec contracts/actors/merge_spec.go --spec
  contracts/actors/registry_spec.go --compose contracts/actors/merge_registry_compose.go --check`,
  and `go run ./scripts/check-go-quality.go` must pass.

## Acceptance Scenarios

1. Real bare repo contains `sofa/candidate/<run>/worker.impl/e1`,
   `sofa/candidate/<run>/worker.impl/e2`, and `sofa/work/<run>/worker.impl` simultaneously.
2. `refs/heads/sofa/work/<run>/worker.impl` resolves to `W2` after the lost-callback reconciliation.
3. The merge target branch's tree equals `W2`'s tree; `W1`'s marker file and `W1` commit are absent
   from its history.
4. `DeleteRun` leaves zero refs under the four managed prefixes for the Run and preserves `main`.

## Constraints

- Integration test build tag only; no Dapr or Podman requirement.
- Zero changes outside the Issue #58 Track 3 slice scope.
- No new generated Actor action; no TLA+ or `contracts/actors/*_spec.go` change is required unless a
  production fix genuinely alters the Actor contract.

## Out of Scope

- New candidate/promotion semantics beyond Track 3c.
- Real worker daemon/harness execution; per-epoch worker commits are produced with the real Git CLI.
- Stage 7 Track A IM gateway, `wontonsched`, and unrelated Actor changes.
