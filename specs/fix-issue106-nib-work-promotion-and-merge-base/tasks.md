# Tasks: Issue #106

## Red / Investigation

- [x] T001 Trace `applyNibTerminalAdoptionLocked` and `planWorkPromotionsLocked`; pin current
  ordering bug with a focused unit test. (Traced: terminal adoption sets SUCCEEDED directly;
  promotion planner skips non-succeeded workers and runs earlier in reconcile. Pinned by
  `TestNibWorkerTerminalAdoptionWaitsForSharedWorkPromotion` and
  `TestAttemptScopePreservesSharedSofaBaseAndWorkBranches`.)
- [x] T002 Trace `attemptScope.scopeBranch` through merge `BasedSource` -> `PrepareWorkspace`;
  add a focused unit test proving shared `sofa/base` refs are currently rewritten with
  `/g<gen>-a<att>`. (Traced: attemptScopedGitAdapter scopes every managed sofa/* read,
  including merge `BasedSource` `sofa/base/...`. Pinned by
  `TestAttemptScopePreservesSharedSofaBaseAndWorkBranches` and
  `TestSofaMergeBareRepoFetchesSharedBaseAndPublishesSharedWork`.)

## Green

- [x] T003 Gate nib worker `SUCCEEDED` on confirmed `sofa/work/...` promotion while preserving
  candidate outcome fields and legacy promotion behavior.
- [x] T004 Ensure failed promotion leaves worker non-succeeded and dependent work undispatched;
  retry/reconcile remains idempotent.
- [x] T005 Fix attempt-scoped Git adapter ref handling so merge fetches exact
  `sofa/base/...` refs and merge output promotes to shared `sofa/work/...`.

## Adversarial / Compatibility Tests (Mandatory)

- [x] T006 Isolation/boundary negative: promotion failure blocks `worker.a` success and
  `worker.b` dispatch; no shared ref exists.
  (`TestNibWorkerPromotionFailureBlocksAndRetriesIdempotently`,
  `TestNibWorkPromotionChainIntegrationFailureBlocksThenRetries`,
  `TestAttemptScopeRejectsStaleCandidateWrite`.)
- [x] T007 Rerun/idempotency/epoch: repeated reconcile does not duplicate promotion or
  regress a confirmed `SUCCEEDED` worker across pause/resume/generation changes.
  (`TestNibWorkerPromotionFailureBlocksAndRetriesIdempotently` asserts one ACK and no
  repeated publish; `TestNibWorkerTerminalAdoptionWaitsForSharedWorkPromotion` exercises
  generation 2 / attempt 1 / epoch 2 candidate resolution.)
- [x] T008 Backward compatibility: candidate `WorkBranch`/`CommitSHA`, merge payload JSON
  `based_source`/`target_branch`, and legacy non-nib worker promotion paths remain unchanged.
  (`TestNibWorkerLegacyRecordWithoutRepoSkipsPromotion`,
  `TestMergeDispatchUsesExactSharedBaseAndWorkRefs`,
  `TestScopedMergeTargetBranchReturnsSharedWorkRef`,
  `TestMergeDigestPreservesSharedTargetAndScopesCandidate`.)
- [x] T009 Real bare-repo integration test: chained `worker.a -> worker.b` promotion ordering
  and negative promotion-failure branch.
  (`TestNibWorkPromotionChainIntegrationPromotesBeforeDownstreamResolve`,
  `TestNibWorkPromotionChainIntegrationFailureBlocksThenRetries`.)
- [x] T010 Real bare-repo integration test: multi-worker merge fetches exact `sofa/base`
  refs and publishes merged `sofa/work` branch cleanly.
  (`TestSofaMergeBareRepoFetchesSharedBaseAndPublishesSharedWork`.)

## Verification

- [x] T011 Run targeted `go test -race -count=1 ./internal/actor/run ./internal/worker/runner`
  and `golangci-lint run ./internal/actor/run/... ./internal/worker/runner/...`.
  (Both PASS: tests `ok`, lint `0 issues`; both integration tests PASS.)
- [x] T012 Write `summary.md` with `## Production Wiring` and `## Rerun & Compat Tests`.
  (Written to `/.sofa/artifacts/summary.md` with exact caller `file:line` and test results.)
