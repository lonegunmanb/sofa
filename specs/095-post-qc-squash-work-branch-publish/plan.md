# Implementation Plan: Post-QC Squashed `work_branch` Publication

**Branch**: `095-post-qc-squash-work-branch-publish` | **Spec**: `spec.md`
**Blueprint**: `docs/stage5/bugfix-post-qc-squash-work-branch.md`

## Constitution Check

| Principle | Compliance |
| :--- | :--- |
| **I. Spec-First Delivery** | This directory (`spec.md`, `plan.md`, `research.md`, `data-model.md`, `contracts/publish-work-branch.md`, `tasks.md`) is authored before production code. |
| **II. Strict TDD** | `tasks.md` lists failing RED tests before each implementation task; RED evidence is captured, then GREEN, then REFACTOR. |
| **III. Pure Core & Real-Dependency Boundaries** | The deterministic `formatSquashCommitMessage` helper is pure. The Git plumbing lives in the existing `internal/git` adapter boundary and keeps `internal/worker/runner` free of direct `os/exec`. Tier 2 exercises a real local bare repository. |
| **IV. Runtime Enforcement Over Prompt Trust** | The squash is unconditional runtime behavior after QC + approval; no LLM prompt encodes it. Errors fail closed before any branch registration/push. |
| **V. Single-Node & Distributed Parity** | The change is inside `WorkerRunner.handleApprovalAndPublish`, shared by both topologies; the same `work_branch` contract is preserved. |
| **VI. Research-First & Surgical Sizing** | One subsystem (publication of one branch), one behavior change, no HCL/golden/API/UI edits. |

## Ordering Guarantee

`handleApprovalAndPublish` keeps this exact order:

1. `human_approval` gating (`GetApproval`, `PendingPublication`, `PendingApproval`) anchored to
   `finalCommitSHA` — **unchanged**.
2. `SquashCommitsSinceBase(ctx, workspaceDir, baseSHA, finalCommitSHA, message)` → `publishSHA`.
3. `RegisterWorkBranch(..., baseSHA)`.
4. `BranchContainsSHA(..., publishSHA)`.
5. `PushCommit(..., publishSHA, existingTip)`.
6. Clear `PendingPublication` (approval mode only).
7. Return `NodeOutcome{Status: StatusSucceeded, WorkBranch, CommitSHA: publishSHA}`.

Approval version binding stays anchored to `finalCommitSHA`; publication uses `publishSHA`.

## Technical Approach

- **Git boundary (prerequisite, slice 094 blueprint §2.2)**: `CLIAdapter.SquashCommitsSinceBase`
  validates SHAs, verifies `baseSHA` is an ancestor, short-circuits on equal/identical trees
  (`(baseSHA, false, nil)`), then `git commit-tree <headTree> -p <baseSHA> -m <message>` with
  fixed `sofa-worker` identity and `GIT_AUTHOR_DATE`/`GIT_COMMITTER_DATE` pinned from
  `headSHA`'s `%at`/`%ct`. Pure plumbing: no worktree/index/HEAD mutation.
  `git.Adapter` gains the method so `internal/worker/runner`'s `GitAdapter` field (typed
  `git.Adapter`) exposes it.
- **Runner**: add unexported `formatSquashCommitMessage` and call the boundary immediately before
  `RegisterWorkBranch`, using `publishSHA` for every downstream publication value.
- **Fake adapter** (`runner_test.go`): record squash calls; when no scripted SHA is set, return
  `(headSHA, true, nil)` so existing publish assertions keep their SHAs.

## Verification Gates

- `gofmt -l .` → empty
- `go vet ./...` → zero warnings
- `go test ./... -count=1` → pass
- `go test -tags=integration -v ./internal/git -run TestCLIAdapter_SquashCommitsSinceBaseIntegration` → pass
- `go test -tags=integration -count=1 ./internal/worker/runner -run 'GitIntegration|Squash'` → pass (container-gated cases reported as skips)
