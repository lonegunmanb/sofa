# Tasks: Post-QC Squashed `work_branch` Publication

Legend: **RED → GREEN → REFACTOR**. Every RED task precedes the implementation it constrains.

## Phase A — Git plumbing boundary (slice 094 prerequisite, blueprint §2.2)

- [x] **T-A1 (RED, Tier 2)**: Add `TestCLIAdapter_SquashCommitsSinceBaseIntegration` in
  `internal/git/cli_integration_test.go`: 3 commits (add/modify/delete) → `rev-list --count
  baseSHA..squashed == 1`, tree equal to head tree, worktree/HEAD untouched, repeated call is
  deterministic, push to work branch succeeds, net-zero chain returns `(baseSHA,false,nil)`,
  non-ancestor base fails. Confirm failure (method missing).
- [x] **T-A2 (GREEN)**: Add `SquashCommitsSinceBase` to `git.Adapter` and implement
  `(*CLIAdapter).SquashCommitsSinceBase` with `merge-base --is-ancestor`, `rev-parse ^{tree}`,
  `show -s --format=%at/%ct`, and `commit-tree` with pinned identity/date env.
- [x] **T-A3**: Add `SquashCommitsSinceBase` to the non-runner fakes
  (`internal/checkpoint/checkpoint_test.go`, `internal/actor/run/run_test.go`) so the interface
  stays satisfied.

## Phase B — Runner publication flow

- [x] **T-B1 (RED, Tier 1)**: `TestFormatSquashCommitMessage` — exact whole-string equality
  (blank line, single trailing newline), asserts `Source-Head-SHA` present and `sofa(ckpt)`
  absent.
- [x] **T-B2 (RED, Tier 1)**: Extend `fakeGitAdapter` with `squashCalls`, `squashSHA`,
  `squashed`, `squashErr`; default `(headSHA, true, nil)` when `squashSHA` is unset.
- [x] **T-B3 (RED, Tier 1)**: `TestWorkerRunner_PublishSquashesCheckpointsBeforePush` — 3
  checkpoint commits (`shaCkpt1..shaCkpt3`), scripted `shaSquashed`; assert one squash call with
  `(non-empty workspaceDir, shaBase, shaCkpt3, expectedMessage)`, one `PushCommit` of
  `shaSquashed` on `WorkBranchName`, `NodeOutcome.CommitSHA == shaSquashed`, `StatusSucceeded`.
- [x] **T-B4 (RED, Tier 1)**: `TestWorkerRunner_PublishZeroChangeWorkerReturnsBaseSHA` — fake
  returns `(shaBase, false, nil)` with `finalCommitSHA == shaBase`; assert
  `NodeOutcome.CommitSHA == shaBase`, no error, squash called with equal base/head, no synthetic
  commit.
- [x] **T-B5 (RED, Tier 1)**: `TestWorkerRunner_PublishFailsClosedWhenSquashErrors` — fake
  returns an error; assert `StatusFailed`, `PushCommit` and `RegisterWorkBranch` never called,
  pending publication untouched.
- [x] **T-B6 (GREEN)**: Add `formatSquashCommitMessage` and wire the squash immediately before
  `RegisterWorkBranch`, using `publishSHA` for `BranchContainsSHA`, `PushCommit`, and
  `NodeOutcome.CommitSHA`.
- [x] **T-B7**: Update `TestWorkerRunnerHumanApprovalVersionBindingAndResume` to assert the
  squash call occurred and the published SHA is the squash result while approval binding stays
  on `shaCkpt1`.

## Phase C — Tier 2 publication assertions

- [x] **T-C1**: `internal/worker/runner/runner_integration_test.go` —
  `TestWorkerRunnerEndToEndGitPodmanAndBlobStoreIntegration`: shared helper
  `requireSquashedWorkBranchPublish` asserts `rev-list --count baseSHA..outcome.CommitSHA == 1`,
  the published tree equals the `Source-Head-SHA` tree, the message is the deterministic one, and
  the `sofa/ckpt/...` branch is not rewritten onto the published SHA.
- [x] **T-C2**: `TestWorkerRunnerHostRuntimeEndToEndIntegration` and
  `TestWorkerRunnerHostQCGatekeeperMutationWithCleanTreeIntegration`: add the single-commit
  work-branch assertion; document the absence of a zero-change integration case.
- [x] **T-C3**: `internal/worker/runner/nesting_workspace_integration_test.go` —
  `TestWorkerRunnerNestingCheckpointPublishesFromTrustedRepoIntegration`: assert the published
  branch is a single squashed commit whose tree equals the trusted checkpoint tree, that the
  message records `Source-Head-SHA = <checkpoint head>`, and that the checkpoint branch keeps its
  own (un-rewritten) commit.

## Phase D — Gates & refactor

- [x] **T-D1 (REFACTOR)**: Keep helpers unexported; no unrelated changes.
- [x] **T-D2**: `gofmt -l .` empty; `go vet ./...` clean; `go test ./... -count=1` green.
- [x] **T-D3**: Tier 2: `TestCLIAdapter_SquashCommitsSinceBaseIntegration` and
  `go test -tags=integration -count=1 ./internal/worker/runner -run 'GitIntegration|Squash'`.
- [x] **T-D4**: Write `/.sofa/artifacts/summary.md`.
