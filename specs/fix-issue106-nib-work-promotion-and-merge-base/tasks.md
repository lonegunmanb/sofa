# Tasks — Issue #106

**Input**: `spec.md`, `plan.md`

## TDD Order

- [x] T001 Red: add unit tests in `internal/actor/run` for nib terminal adoption recording candidate
  branch/SHA and NOT marking `SUCCEEDED` before `sofa/work/...` promotion confirmation
  (`TestIssue106NibWorkerAdoptionDefersSuccessUntilPromotion`).
- [x] T002 Red: add failure-path test proving a failed promotion leaves the node non-`SUCCEEDED` and does
  not dispatch downstream `worker.b`
  (`TestIssue106NibWorkerPromotionFailureBlocksSuccessAndDownstream`).
- [x] T003 Red: add idempotency/rerun test proving a confirmed promotion is not pushed twice and a lost
  in-flight callback reconciles the remote tip
  (`TestIssue106WorkPromotionPublishedRequiresExactConfirmedSHA`,
  `TestIssue106NibWorkerLostPromotionCallbackReconcilesRemoteTip`).
- [x] T004 Red: add test proving `attemptScope` / merge dispatch preserves exact
  `sofa/base/<run>/<node>` without `/g<gen>-a<att>` while candidate/work refs remain scoped
  (`TestAttemptScopePreservesSoBaseAnchorRefs`,
  `TestIssue106MergeScopedTargetNormalizesAndGatesSharedPromotion`).
- [x] T005 Red: add real bare-local-Git integration test for chained `worker.a -> worker.b` over nib
  terminal adoption, including negative promotion failure case
  (`TestIssue106_BareRepoNibWorkerPromotionBeforeDownstream`,
  `TestIssue106_BareRepoNibWorkerPromotionFailureBlocksDownstream`).
- [x] T006 Red: add real bare-local-Git integration test for a `merge` node consuming multiple nib worker
  branches, asserting exact `sofa/base/<run>/<node>` fetch and published `sofa/work/<run>/<node>`
  (`TestIssue106_BareRepoNibMergeBaseParityAndWorkPromotion`).
- [x] T007 Green: implement candidate outcome propagation and durable nib promotion gate in
  `internal/actor/run` (`nib_terminal_ack.go`, `work_promotion.go`, `run_actor.go`, `task_dispatcher.go`).
- [x] T008 Green: align merge base ref dispatch/execution (`internal/worker/runner`, `internal/actor/run`),
  including moving attempt-scoped merge target writes out of `sofa/work/` into the candidate namespace
  before promoting the final integrated commit to shared `sofa/work/<run>/<merge>`.
- [x] T009 Compatibility: verify existing legacy worker/merge tests and CLI/JSON contracts remain green
  (`TestIssue106NibWorkerAdoptionAttemptZeroKeepsLegacySuccess`,
  `TestIssue106MergeSharedTargetKeepsLegacyImmediateSuccess`,
  `TestSofaMergeTaskExecutorAttemptScopedSuccess`, full `internal/worker/runner` and `internal/actor/run` suites).
- [x] T010 Verify: run targeted `go test -race -count=1` for changed packages and `golangci-lint run` for
  changed packages (`go test -race -count=1 ./internal/worker/runner ./internal/actor/run` PASS;
  `golangci-lint run ./internal/worker/runner/... ./internal/actor/run/...` 0 issues; `nib/` untouched).
- [x] T011 Sync-path retry regression: make synchronous (`TaskDispatcher == nil`) candidate-resolution
  and promotion push failures non-fatal and retryable
  (`TestIssue106SyncCandidateResolutionFailureRemainsRetryable`,
  `TestIssue106SyncPromotionFailureRemainsRetryable`), asserting `RUNNING` status, preserved
  `WorkPromotionPending`, no downstream dispatch, and exact-SHA confirmation on retry.
- [x] T012 QC-002 retry convergence: preserve the matching ref-scoped `InFlightSHA` and `LastError` on
  uncertain synchronous push errors and failed remote-tip probes, keep the reconcile reminder armed
  and run/node `RUNNING`/`WorkPromotionPending`, and probe the remote tip before any replacement push
  so an exact tip confirms success and a differing tip becomes the replacement lease
  (`TestIssue106SyncLostPromotionReconcilesRemoteTipBeforeRetry` subcases
  `push_succeeds_but_response_is_lost` and
  `in_flight_probe_fails_then_observes_different_remote_tip`; updated
  `TestIssue106SyncPromotionFailureRemainsRetryable`,
  `TestIssue106NibWorkerPromotionFailureBlocksSuccessAndDownstream`,
  `TestIssue106NibWorkerFailedPromotionReconcilePreservesInFlight`). Verified with focused tests,
  `go test -race -count=1 ./internal/actor/run`, `golangci-lint run ./internal/actor/run/...`, and
  formatting checks.
- [x] T013 QC-003 private sync recovery & QC-004 async grace fixture: carry `tokenRef`/`sshKeyRef` on
  `workPromotionReconcileAction`, resolve them outside the planning lock before `BranchContainsSHA`,
  preserve `InFlightSHA` on reconcile credential/probe errors without persisting or logging resolved
  secrets (`TestIssue106SyncPrivatePromotionRecoversWithResolvedCredentials`), and update
  `TestIssue106_BareRepoNibWorkerPromotionFailureBlocksDownstream` to prove no retry occurs inside the
  35s in-flight grace window and that clock-advanced reconciliation promotes the exact candidate SHA
  before `worker.b` submits. Verified with focused `-race` tests, `golangci-lint`, and the bare-repo
  integration test.
