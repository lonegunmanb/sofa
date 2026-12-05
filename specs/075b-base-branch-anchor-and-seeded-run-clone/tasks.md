# Tasks 075b — `sofa/base` anchors + seeded diverged runs

Legend: **RED** tasks write a failing test first and record the observed failure; **GREEN** tasks
implement the minimum to pass. A RED task is only `[x]` once the failure was actually observed.

## Phase 0 — Spec artifacts

- [x] T000 Author `spec.md`, `plan.md`, `research.md`, `data-model.md`, four contracts,
      `quickstart.md`, `tasks.md` (this file).

## Phase 1 — RED: `internal/git`

- [x] T101 `ledger_test.go`: `TestLedgerBaseBranchKindAndName` — `KindBaseBranch` is valid,
      `BaseBranchName` format, determinism, distinct nodes.
- [x] T102 `ledger_test.go`: `TestLedgerRegisterBaseBranchIdempotentAndImmutable` — same
      `(repo, branch, sha)` no-op at any epoch; different SHA rejected at equal/lower epoch;
      accepted when `epoch > existing.Epoch`.
- [x] T103 `ledger_test.go`: `TestLedgerPlanCleanupIncludesBaseBranches` — anchors listed,
      preserves/protected omitted.
- [x] T104 `ledger_test.go`: `TestAnchorBranchesAtCommitsSingleFetchSinglePush` — recording fake
      asserts one deduped `fetch --depth=1` and one multi-refspec `push`, and managed-prefix
      validation rejects `main`.
- [x] T105 `cli_integration_test.go` (`-tags integration`) — local bare repo `C1`, force-rewrite
      `main` to unrelated `C2`, `AnchorBranchAtCommit` pins `sofa/base/run-1/worker_a` at `C1`,
      and `sofa/work/run-2/worker_a` can be derived from `C1`; plus 15-branch batch = one fetch /
      one push.

Run and record failure evidence:
`go test ./internal/git -run 'BaseBranch|AnchorBranches' -count=1`

Observed RED evidence (before implementation):

```
internal/git/ledger_test.go:221:14: undefined: KindBaseBranch
internal/git/ledger_test.go:222:21: undefined: BaseBranchName
internal/git/cli_integration_test.go:1188:9: undefined: BranchAnchorSpec
internal/git/cli_integration_test.go:1201:22: undefined: AnchorBranchAtCommit
```

## Phase 2 — GREEN: `internal/git`

- [x] T201 `ledger.go`: `KindBaseBranch` + `isValidBranchKind` + `BaseBranchName`.
- [x] T202 `ledger.go`: `Register` base-branch idempotency/immutability/epoch advance; document
      `PlanCleanup` base-branch coverage.
- [x] T203 `cli.go`: `BranchAnchorSpec`, `AnchorBranchAtCommit`, `AnchorBranchesAtCommits`,
      managed-prefix validation, single fetch / single push, temp-repo cleanup.
- [x] T204 Re-run Phase 1 tests green.

## Phase 3 — RED: `internal/actor/node`

- [x] T301 `node_test.go`: `TestNodeActor_SeedReusedNodeIdempotent` — seed sets
      epoch/status/outcome/artifacts/reused_from and persists; repeat is a no-op with no extra
      save; a running node is not overwritten.
- [x] T302 `node_test.go`: `TestNodeActor_SeedReusedNodeResetForRerun` — reset ⇒ epoch 2,
      `PENDING`, `reused_from` cleared, outcome/checkpoints cleared.

Run and record failure evidence:
`go test ./internal/actor/node -run TestNodeActor_SeedReusedNode -count=1`

Observed RED evidence (before implementation):

```
internal/actor/node/node_test.go:5489:16: undefined: node.SeedReusedNodeReq
internal/actor/node/node_test.go:5512:23: undefined: node.ReusedNodeOrigin
internal/actor/node/node_test.go:5533:21: undefined: node.SeedReusedNodeReq
```

## Phase 4 — GREEN: `internal/actor/node`

- [x] T401 `types.go`: `ReusedNodeOrigin`, `SeedReusedNodeReq/Resp`, `ReusedFrom` on
      `GetNodeStateResp`.
- [x] T402 `actor.go`: `ReusedFrom` persisted field + deep clone; `SeedReusedNode` implementation;
      `ResetForRerun` clears `ReusedFrom`; `GetState` projects it.
- [x] T403 Re-run Phase 3 tests green.

## Phase 5 — RED: `internal/actor/run`

- [x] T501 `run_test.go`: extend `fakeNodeController` with `SeedReusedNode` (record calls) — this
      is a compile-time RED for the new `NodeController` method.
- [x] T502 `run_test.go`: `TestRunActor_StartRunSeededDivergedNodes` — `worker.plan` seeded
      SUCCEEDED + artifacts cloned, `worker.impl` pinned; first reconcile dispatches `worker.impl`
      from the pinned SHA and never dispatches `worker.plan`; ledger seed registered; lineage
      persisted/exposed; `DeleteRun(run-1)` removes `runs/run-1/` and `sofa/*/run-1/*`, yet
      `run-2` completes.
- [x] T503 `run_test.go`: `TestRunActor_StartRunSeededDynamicChildren` — seed an expanded
      `dynamic_worker` parent plus an instance absent from the plan snapshot; parent is not
      re-expanded and the seeded child is not dispatched.

Run and record failure evidence:
`go test ./internal/actor/run -run 'TestRunActor_StartRunSeeded' -count=1`

Observed RED evidence (before implementation):

```
internal/actor/run/run_test.go:5137:17: undefined: run.DivergeLineage
internal/actor/run/run_test.go:5155:5: unknown field SeededNodes in struct literal of type run.StartRunReq
internal/actor/run/run_test.go:5211:27: state.PublishedArtifacts undefined
```

Observed behavioural RED evidence (after the types compiled, before `applyRunSeeds`):

```
--- FAIL: TestRunActor_StartRunSeededDivergedRunSkipsReusedUpstream
    run_test.go:5169: Should be zero, but was 1
        Messages: a seeded upstream must never be dispatched
    run_test.go:5170: "[]" should have 1 item(s), but has 0
        Messages: the reused worker must be seeded into its NodeActor
--- FAIL: TestRunActor_StartRunSeedsExpandedDynamicChildren
    run_test.go:5297: Should be zero, but was 1
        Messages: dynamic_worker.tasks[a] is reused and must not be dispatched
--- FAIL: TestRunActor_SeededDivergedRunSurvivesParentRunDeletion
    run_test.go:5409: expected: "SUCCEEDED" actual: "RUNNING"
```

## Phase 6 — GREEN: `internal/actor/run`

- [x] T601 `types.go`: `DivergeLineage`, `SeededNodeSpec`, `PinnedBaseSpec`, new `StartRunReq`
      fields, `Lineage` on `GetRunStateResp`, `SeedReusedNode` on `NodeController`.
- [x] T602 `run_actor.go`: persist/project `Lineage`.
- [x] T603 `run_actor.go`: `applySeededStartState` (ledger entries, seeded nodes/artifacts, pinned
      bases) called after `seedPlanNodesRecursive`.
- [x] T604 `run_actor.go`: `seedReusedNodeActors` with `errgroup` limit 8, before first reconcile.
- [x] T605 `types.go`: `daprNodeController.SeedReusedNode` for Dapr parity.
- [x] T606 Re-run Phase 5 tests green.

## Phase 7 — Verification

- [x] T701 `gofmt -l .` prints nothing.
- [x] T702 `go vet ./...`.
- [x] T703 `go test ./internal/git ./internal/actor/node ./internal/actor/run -count=1`.
- [x] T704 `go test ./... -count=1`.
- [x] T705 `go test -tags integration ./internal/git -count=1`.
- [x] T706 Write `/.sofa/artifacts/summary.md`.

## Phase 8 — QC round 1 repairs (11 blockers)

Every repair below was driven by a test that was first observed to **fail** against the defect.
Behavioural RED evidence was produced by temporarily reverting the guard under test (mutation),
running the covering test, then restoring the source.

### Phase 8.1 — Blocker tests (RED)

- [x] T801 QC-001 `internal/actor/run/anchor_integration_test.go`:
      `TestRunActorRealGitPublishesDurableBaseAnchorOnFirstPin` (real bare remote, first pin pushes
      `sofa/base/<run>/<node>`, retry after a `main` force-rewrite still opens a workspace, refuses
      only when the anchor is unpublished) and `TestRunActorRealGitRejectsUnregisteredAnchorTarget`.
- [x] T802 QC-002 `ledger_test.go`: `TestAnchorBranchesAtCommitsRequiresLedgerAuthorization` —
      an allowed `sofa/work/` prefix with no registered ledger entry is rejected before any remote
      mutation; a protected source ref can never be registered in the first place.
- [x] T803 QC-003 `run_test.go`: `TestRunActor_StartRunSeedRPCFailureIsRecoveredOnRetry`,
      `TestRunActor_StartRunSeedRefusalBlocksAcceptanceUntilConfirmed`,
      `TestRunActor_StartRunSeedRefusalAtAdvancedEpochIsObsolete`.
- [x] T804 QC-004 `node_test.go`: seed → `ResetForRerun` → delayed seed regression.
- [x] T805 QC-005 `run_test.go`: `TestRunActor_StartRunRejectsSeededLedgerEntryFromParentRun`.
- [x] T806 QC-006 `run_test.go`: `TestRunActor_PinnedMergeKeepsRefDifferentFromPlanUpstream`.
- [x] T807 QC-007 `run_test.go`: rebuilt
      `TestRunActor_SeededDivergedRunSurvivesParentRunDeletion` on shared real-deps harness.
- [x] T808 QC-008 `run_test.go`: `TestRunActor_StartRunSeedsExpandedDynamicChildren` now seeds the
      expanded parent snapshot (reversed `DynamicKeys`, marker `DynamicElements`).
- [x] T809 QC-009 `ledger_test.go`: `--bare` command-shape assertion in
      `TestAnchorBranchesAtCommitsSingleFetchSinglePush`.
- [x] T810 QC-010 `cli_integration_test.go`:
      `TestCLIAdapter_AnchorBranchesKeepsRewrittenCommitReachable` anchored while `main` still
      served `C1`, forced the rewrite, reopened a workspace from the anchor, derived
      `sofa/work/run-2/...`, and re-opened the retry workspace.
- [x] T811 QC-011 `run_test.go`: `TestRunActor_PinnedDynamicChildKeepsAggregateMetadata`.

### Phase 8.2 — GREEN repairs

- [x] T821 `internal/git/ledger.go`: `KindBaseBranch` + `BaseBranchName` + `RunBranchSegment`,
      base-branch `Register` invariants (idempotent for the same triple, immutable otherwise,
      forward move only on an explicit epoch advance), `EnsureWritable` (registration +
      protected-source authorization) / `EnsureDeletable`, `Lookup`, and `sofa/base/...` in
      `PlanCleanup`.
- [x] T822 `internal/git/cli.go`: `AnchorBranchAtCommit(s)` authorizes every target through the
      configured `Ledger` before any mutation, runs in one `git init --bare` scratch repository and
      issues exactly one `fetch --depth=1` plus one multi-refspec `push`.
- [x] T823 `internal/actor/node`: `SeedReusedNode` is fenced to the initialization epoch
      (`CurrentEpoch <= 1`) so a delayed retry can never resurrect a reset rerun;
      `DispatchSpec`/`StartOrResumeReq` carry `BaseAnchorRef`, materialized as the clone ref in
      `buildDaemonStartNodeRequest`.
- [x] T824 `internal/actor/run`: `ensureBaseAnchorLocked` registers the anchor in the durable ledger
      and re-pins with an explicit epoch advance, `publishBaseAnchors` pushes it before dispatch and
      fails the run when unpublished, `dispatchBaseAnchorRef`/`dispatchBaseSource` serve the durable
      fetch ref.
- [x] T825 `internal/actor/run`: `reconcileMergeNodeLocked` never normalizes a pinned
      `(BasedSource, BaseSHA)` pair; the merge enqueue carries the pinned ref.
- [x] T826 `internal/actor/run`: `validateSeededLedgerEntryRun` rejects seeded refs outside the new
      Run's deterministic names; `ensurePinnedNodeRecord` initializes pinned dynamic instances with
      their aggregate metadata.
- [x] T827 `internal/actor/run`: `SeedsApplied` + `resumeRunInitialization` make seeding a
      recoverable initialization phase; a refused or empty seed response at the initialization epoch
      is an error, and `StartRun` short circuits resume the phase instead of reporting acceptance.

### Phase 8.3 — Observed RED evidence (mutation-restored failures)

```
### QC-001 (publishBaseAnchors skipped)
--- FAIL: TestRunActorRealGitPublishesDurableBaseAnchorOnFirstPin
    git [... rev-parse --verify refs/heads/sofa/base/run-2/worker_impl_a88d5ff9] failed:
    fatal: Needed a single revision
### QC-002 (ledger authorization skipped in AnchorBranchesAtCommits)
--- FAIL: TestAnchorBranchesAtCommitsRequiresLedgerAuthorization
    Expected error with "branch is not registered in ledger" in chain but got nil.
### QC-003 (seed refusal treated as success)
--- FAIL: TestRunActor_StartRunSeedRefusalBlocksAcceptanceUntilConfirmed
    An error is expected but got nil.  Messages: an unconfirmed seed must not be accepted
### QC-004 (epoch fence removed from SeedReusedNode)
--- FAIL: TestNodeActor_SeedReusedNodeResetForRerun
    Messages: seeding must be fenced to the initialization epoch
    expected: "PENDING"   Messages: a fenced seed must leave the rerun pending
### QC-005 (validateSeededLedgerEntryRun skipped)
--- FAIL: TestRunActor_StartRunRejectsSeededLedgerEntryFromParentRun
    An error is expected but got nil.
### QC-006 (pinned-pair guard removed from merge reconcile)
--- FAIL: TestRunActor_PinnedMergeKeepsRefDifferentFromPlanUpstream
    expected: "sofa/work/run-2/worker_plan_db129e09"
    Messages: the pinned ref must not be normalized to the plan upstream
### QC-007 (child pinned to the parent ref instead of its own)
--- FAIL: TestRunActor_SeededDivergedRunSurvivesParentRunDeletion
    "sofa/work/run-1/worker_plan_db129e09" should not contain "/run-1/"
    Messages: the diverged node must dispatch from a child-owned ref
### QC-008 (seeded expansion metadata dropped)
--- FAIL: TestRunActor_StartRunSeedsExpandedDynamicChildren
    expected: []interface {}{"b", "a"}
    Messages: the seeded expansion keys must not be re-evaluated from the plan
### QC-009 (scratch repo initialised with a worktree)
--- FAIL: TestAnchorBranchesAtCommitsSingleFetchSinglePush
    expected: []string{"init", "--bare"}
    Messages: the batch anchor repository must be a minimal bare repository
### QC-010 (anchor push skipped)
--- FAIL: TestCLIAdapter_AnchorBranchesKeepsRewrittenCommitReachable
    git fetch: exit status 128 (fatal: couldn't find remote ref
    refs/heads/sofa/base/run-1/worker_a_e28ee474)
### QC-011 (pinned dynamic instance created without aggregate metadata)
--- FAIL: TestRunActor_PinnedDynamicChildKeepsAggregateMetadata
    expected: string("dynamic_worker.tasks")
    Messages: a pinned dynamic instance must stay attached to its aggregate
```

### Phase 8.4 — Re-verification

- [x] T831 `gofmt -l .` prints nothing.
- [x] T832 `go vet ./...`.
- [x] T833 `go test ./internal/git ./internal/actor/node ./internal/actor/run -count=1`.
- [x] T834 `go test ./... -count=1`.
- [x] T835 `go test -tags integration ./internal/git -count=1`.
- [x] T836 `go test -tags integration ./internal/actor/run -run 'TestRunActorRealGit' -count=1`
      (the pre-existing `daprd`-backed Dapr integration tests cannot run in this container because
      the `daprd` binary is absent; they are unrelated to this slice).
- [x] T837 Refresh `/.sofa/artifacts/summary.md`.

## Phase 9 — QC round 2 repairs (7 blockers)

Round 2 re-opened QC-001/002/003/007 (verification continued) and added QC-012/013/014. Each new
repair is driven by a test that was first observed to fail against the defect; the reproducible
RED evidence again comes from a temporary revert (mutation) of the guard under test.

### Phase 9.1 — Blocker tests (RED)

- [x] T901 QC-012 `internal/git/cli_integration_test.go`:
      `TestCLIAdapter_AnchorBranchRepinMovesDivergentTip` — against a real bare remote, anchor `C1`,
      prove an unleased divergent re-pin is rejected as non-fast-forward and leaves the authorised
      tip untouched, prove a `--force-with-lease` re-pin to the divergent `C2` succeeds, prove
      `PrepareWorkspace` then opens the anchor workspace at `C2`, and prove a stale lease is refused.
- [x] T902 QC-013 `run_test.go`: `TestRunActor_BaseAnchorUsesResolvedCredentials` — the source
      declares `token_ref = "SOFA_ANCHOR_TOKEN"`, only the run-scoped `ConfigManager` holds the
      value, and the published anchor must carry the resolved value rather than the raw key.
- [x] T903 QC-014 `run_test.go`: `TestRunActor_PinnedMergeRerunRebaselinesCoherently` — a pinned
      merge (`BasedSource` = a ref that is *not* the plan upstream) is re-baselined by a rerun; the
      pin latch must be released with the pair and the next persist must hold a coherent
      `(based_source, base_sha)` pair plus a re-derived dispatch anchor.
- [x] T904 QC-007 `internal/actor/run/anchor_integration_test.go`:
      `TestRunActorRealGitSeededDivergedRunSurvivesParentDeletion` — one real bare remote and one
      real `blob.LocalStore` shared by both Runs; the child owns its refs at the pinned SHA, the
      parent `DeleteRun` really removes its refs and `runs/run-1/` objects, and the child then opens
      its pinned workspace from its own anchor and reads its own artifact copy before completing.

### Phase 9.2 — GREEN repairs

- [x] T911 `internal/git/cli.go`: `BranchAnchorSpec.ExpectedOldSHA` + the `expectedOldSHA` parameter
      on `AnchorBranchAtCommit`; `AnchorBranchesAtCommits` emits one
      `--force-with-lease=refs/heads/<branch>:<expected-old>` per re-pinned ref inside the single
      push, so an epoch-authorised move to a non-descendant commit succeeds while a concurrent,
      unrecorded advance of the same ref still loses. Two different commits targeting one ref are
      rejected by name before any mutation.
- [x] T912 `internal/actor/run`: `ensureBaseAnchorLocked` reads the authorised prior tip from
      `Ledger.Lookup` before registering the epoch advance and carries it as the anchor lease;
      first pins and same-SHA republishes keep the create-only push.
- [x] T913 `internal/actor/run`: `resolveAnchorAuth` maps the configured credential keys onto the
      run-scoped resolved values through `resolveGitAuth` (run ID, namespace, run overrides) — the
      same path `resolveBranchBaseSHA`/`DeleteRun` use — and `ensureBaseAnchorLocked` defers that
      resolution until an anchor is actually queued.
- [x] T914 `internal/actor/run`: `clearBasePair` also clears `BasePairPinned`, so a cascade reset
      releases the latch with the pair it guarded; `reconcileMergeNodeLocked` additionally repairs a
      latch that has no ref (an empty ref cannot be the pinned half of a pair, and honouring it
      would keep `refDrifted` true forever).
- [x] T915 `specs/.../contracts/batch-anchor-cli.md` documents `expected_old_sha`, the lease
      semantics table, the create-only default, and the `git init --bare` scratch repository.

### Phase 9.3 — Observed RED evidence (mutation-restored failures)

```
### QC-012 (lease emission removed from AnchorBranchesAtCommits)
--- FAIL: TestCLIAdapter_AnchorBranchRepinMovesDivergentTip
    Error: Received unexpected error:  git push ... exit status 1
    (fatal: refusing to update ref ... non-fast-forward)
### QC-013 (resolveAnchorAuth degraded to the raw AuthConfig)
--- FAIL: TestRunActor_BaseAnchorUsesResolvedCredentials
    expected: "resolved-anchor-secret"
    actual  : "SOFA_ANCHOR_TOKEN"
    Messages: the anchor must publish with the run-scoped resolved credential
### QC-014 (BasePairPinned left set by clearBasePair)
--- FAIL: TestRunActor_PinnedMergeRerunRebaselinesCoherently
    Error: Should not be: true
    Messages: a cascade reset re-baselines the merge, so the pin latch must be released with the pair
### QC-007 (DeleteRun skipped sofa/base/ cleanup)
--- FAIL: TestRunActorRealGitSeededDivergedRunSurvivesParentDeletion
    Error: Should be empty, but was e8ec559bd6a0648b97ba90fd6daf1bf26872f547
    Messages: the parent's ref sofa/base/run-1/worker_plan_db129e09 must be gone from the shared remote
### QC-007 (DeleteRun purged the wrong blob prefix)
--- FAIL: TestRunActorRealGitSeededDivergedRunSurvivesParentDeletion
    Error: An error is expected but got nil.
    Messages: DeleteRun must wipe the parent's artifact objects
```

### Phase 9.4 — Re-verification

- [x] T931 `gofmt -l .` prints nothing.
- [x] T932 `go vet ./...`.
- [x] T933 `go test ./internal/git ./internal/actor/node ./internal/actor/run -count=1`.
- [x] T934 `go test ./... -count=1`.
- [x] T935 `go test -tags integration ./internal/git -count=1`.
- [x] T936 `go test -tags integration ./internal/actor/run -run 'TestRunActorRealGit' -count=1`
      (three real-Git actor tests pass; the pre-existing `daprd`-backed Dapr integration tests still
      cannot run in this container because the `daprd` binary is absent).
- [x] T937 Refresh `/.sofa/artifacts/summary.md`.

## Phase 10 — QC round 3: accepted blockers 001 / 003 / 015 / 016 / 017

### Phase 10.1 — RED tests (written before the repairs)

- [x] T1001 `internal/git/ledger_test.go`: `TestAnchorBranchesAtCommitsFirstPublicationIsCreateOnly`
      — a batch whose target already carries another tip must be refused before any mutation when
      no lease is supplied, and accepted when the lease matches; an identical-tip replay is a no-op.
- [x] T1002 `internal/git/cli_integration_test.go`:
      `TestCLIAdapter_AnchorBranchFirstPublicationRejectsFastForwardTip` — real bare repo, an anchor
      at `C1`, then `C2` as a **direct descendant** of `C1`; a batch that also fetches `C1` (the
      existing anchor tip) must still be refused, must not publish its sibling target, must accept
      the same move with `ExpectedOldSHA = C1`, and must treat replays as no-ops.
- [x] T1003 `internal/actor/run/run_test.go`: `TestRunActor_SerializedSliceZeroAnchorsRollingBaseline`
      — a serialized slice whose zero slice pins a rolling external source must register and publish
      `sofa/base/<run>/<node>` even though no locked baseline pair is supplied.
- [x] T1004 `internal/actor/run/run_test.go`: `TestRunActor_ZeroCandidateMergeAnchorsPinnedBase` — a
      zero-candidate merge pins and publishes its base anchor before the pass-through completes it.
- [x] T1005 `internal/actor/run/run_test.go`: `TestRunActor_ReconcileRefusesToPlanBeforeSeeding` —
      `Reconcile` called directly on a snapshot with `seeds_applied=false` finishes the seed phase
      and dispatches nothing while the marker is false.
- [x] T1006 `internal/actor/run/run_test.go`: `pinnedRepinFixture` +
      `TestRunActor_ReplayedBaseAnchorRepinKeepsItsLease` /
      `TestRunActor_ReplayedBaseAnchorRepinRejectsStaleLease` — the pending re-pin persists the
      authorised prior tip, the replay reuses it, and a stale lease still loses.
- [x] T1007 `internal/actor/run/run_test.go`:
      `TestRunActor_PinnedWorkerBaseKeepsDeclaredRepository`,
      `TestRunActor_PinnedMergeBaseKeepsDeclaredRepository`,
      `TestRunActor_CascadeResetReleasesPinnedRepository` — a pinned baseline keeps the declared
      repository alongside ref and SHA, and an intentional re-baseline releases all three.
- [x] T1008 `internal/actor/run/anchor_integration_test.go`:
      `TestRunActorRealGitReplayedBaseAnchorRepinKeepsItsLease` — real bare remote: first pin
      publishes the merge anchor, the upstream work branch is force-rewritten to an unrelated
      history, the re-pin publication is held so the persisted state is the post-crash window, a
      fresh adapter replays it, the ref moves, and `PrepareWorkspace` opens at the replayed tip.

### Phase 10.2 — GREEN implementation

- [x] T1010 `internal/git/cli.go`: one `lsRemoteBranchTips` probe per batch before any mutation, the
      create-only / identical-tip / unleased / stale-lease / authorised-move classification, and one
      `--force-with-lease` refspec per pending publication (an empty tip means "must not exist").
- [x] T1011 `internal/actor/run/run_actor.go`: `ensureBaseAnchorLocked` is called unconditionally on
      every pin path (serialized slice zero included) and derives everything from the record's own
      `(based_source, base_sha)` pair, and `reconcileMergeNodeLocked` anchors before the
      zero-candidate pass-through.
- [x] T1012 `internal/actor/run/run_actor.go`: `Reconcile` gates on `SeedsApplied` and finishes the
      initialization phase through the shared `completeSeedingPhase`, so a reminder-driven pass can
      never plan or dispatch with missing seeded outcomes.
- [x] T1013 `internal/actor/run/run_actor.go`: `nodeStateRecord.BaseAnchorExpectedOldSHA` is
      persisted with the pending publication, reused when the action is rebuilt after a state
      reload, and cleared once the push is confirmed.
- [x] T1014 `internal/actor/run/run_actor.go`: the pinned `RepoURL` is preserved while
      `BasePairPinned` (worker dispatch and merge reconcile) and released by `clearBasePair`
      together with the ref and SHA.
- [x] T1015 `specs/.../contracts/batch-anchor-cli.md` documents the create-only compare-and-swap,
      the one-probe-per-batch shape, the classification table, and the abort-before-mutation rule.

### Phase 10.3 — Observed RED evidence (mutation-restored failures)

```
### QC-015 (the rebuilt action dropped the persisted lease)
--- FAIL: TestRunActorRealGitReplayedBaseAnchorRepinKeepsItsLease
    Error: Should be empty, but was anchor 32633dc9... at sofa/base/run-2/merge_integrate_e2709402:
      anchor target "sofa/base/run-2/merge_integrate_e2709402" already exists at 8d364605...:
      an existing anchor tip must not be advanced without an authorised re-pin lease
      (i.e. the replay degenerated into a create-only push against an existing ref)

### QC-016 (both pinned-repository overrides disabled)
--- FAIL: TestRunActor_PinnedWorkerBaseKeepsDeclaredRepository
    expected pinnedForkRepo, actual https://github.com/example/sofa.git
--- FAIL: TestRunActor_PinnedMergeBaseKeepsDeclaredRepository
    expected pinnedForkRepo, actual https://github.com/example/sofa.git
--- FAIL: TestRunActor_CascadeResetReleasesPinnedRepository
    expected the released repository, actual the pinned one

### QC-017 (pre-repair shape: no create-only guard and no lease for an empty expected tip)
--- FAIL: TestCLIAdapter_AnchorBranchFirstPublicationRejectsFastForwardTip
    Error: "git push: exit status 1 (... * [new branch] ce7dfaf8 -> sofa/base/run-1/worker_sibling_0bcd62c2
      ! [rejected] 74339ef1 -> sofa/base/run-1/worker_ff_58c150b4 (fetch first) ...)"
      does not contain "authorised re-pin lease"
      (the batch half-published its sibling and then failed for an unrelated reason)
```

### Phase 10.4 — Re-verification

- [x] T1031 `gofmt -l .` prints nothing.
- [x] T1032 `go vet ./...`.
- [x] T1033 `go test ./internal/git ./internal/actor/node ./internal/actor/run -count=1`.
- [x] T1034 `go test ./... -count=1`.
- [x] T1035 `go test -tags integration ./internal/git -count=1`.
- [x] T1036 `go test -tags integration ./internal/actor/run -run 'TestRunActorRealGit' -count=1`.
- [x] T1037 Refresh `/.sofa/artifacts/summary.md`.
