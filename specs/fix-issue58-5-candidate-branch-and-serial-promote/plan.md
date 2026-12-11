# Implementation Plan — Issue #58 Track 3c

## Constitution Check

- Spec-First: this directory defines the slice.
- TDD: failing Tier 1 tests are authored before production changes.
- Pure core: candidate naming, ledger kind/prefix logic, promotion state ledgers, and SHA verification helpers remain deterministic.
- Runtime enforcement: promotion gating is enforced by RunActor state, not prompts.
- Surgical scope: no changes to suspended Stage 7 Track A, `wontonsched`, or unrelated actors.

## Technical Approach

1. `internal/git`
   - Add `KindCandidateBranch`, `CandidateBranchName`, candidate managed prefix/kind validation.
   - Extend `IntegrateCandidate` with an approved candidate SHA and verify the fetched SHA before integrating the fetched commit. Add a pure `verifyCandidateSHA` helper for Tier 1 coverage.
2. `internal/worker/runner`
   - Publish/register only `sofa/candidate/...`, create-only/same-SHA idempotent.
   - Forward `CandidateCommitSHA` through `MergeCandidateRequest`.
3. `internal/actor/node`
   - Register candidate kind; enforce exact `CandidateBranchName` and current epoch; emit candidate kind in snapshots.
4. `internal/actor/run`
   - Persist ref-keyed `WorkPromotions` with desired/in-flight/promoted SHAs and state.
   - Plan reconcile/lost-callback convergence and promotion outside the actor lock; gate publication consumers.
   - Enqueue merge candidates with the candidate ref and approved SHA.
5. `internal/actor/merge` and `internal/actor/gen/merge`
   - Persist/forward `CandidateCommitSHA`.
6. `internal/worker/daemon`
   - Forward `CandidateCommitSHA` into `ExecuteMergeCandidate`.

## Risks / Mitigations

- Lost promotion callbacks: reconcile through `ls-remote` (`BranchContainsSHA`) before retrying a push; keep the ref-keyed record independent from node reset.
- Test compatibility: legacy outcomes that report a work branch are normalized to the candidate namespace for the authoritative epoch.
- Ref D/F conflicts: candidate refs are `sofa/candidate/<run>/<node>/e<epoch>`, never children of `sofa/work/<run>/<node>`.
