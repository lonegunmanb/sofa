# Contract: `work_branch` Publication after QC + Approval

**Consumers**: `WorkerRunner.handleApprovalAndPublish`, `NodeActor` / `RunActor`, downstream
`merge.integrate`, `preserve`, `github_pr`.

## 1. Deterministic message

`formatSquashCommitMessage(runID, nodeAddr string, epoch uint64, baseSHA, sourceHeadSHA string) string`
returns exactly (single trailing newline, no CR, no wall-clock, no randomness, no
`sofa(ckpt):` prefix):

```
sofa: <nodeAddr>\n
\n
Run-ID: <runID>\n
Node: <nodeAddr>\n
Epoch: <epoch>\n
Base-SHA: <baseSHA>\n
Source-Head-SHA: <sourceHeadSHA>\n
```

`Source-Head-SHA` MUST be `finalCommitSHA` so auditors can reverse-look-up the checkpoint chain.

## 2. Call ordering (strict)

In `handleApprovalAndPublish`, after the `human_approval` gate returns a version match:

1. `squashMsg := formatSquashCommitMessage(...)`
2. `publishSHA, _, err := GitAdapter.SquashCommitsSinceBase(ctx, workspaceDir, baseSHA, finalCommitSHA, squashMsg)`
   - On `err != nil`: return `NodeOutcome{Status: StatusFailed, FailureReason: err.Error()}, err`
     and call **none** of `RegisterWorkBranch` / `BranchContainsSHA` / `PushCommit`, and do not
     clear `PendingPublication`.
3. `RegisterWorkBranch(ctx, epoch, repoURL, workBranch, baseSHA)`
4. `existingTip, _, err := BranchContainsSHA(ctx, repoURL, workBranch, publishSHA, auth)`
5. If `existingTip != publishSHA`: `PushCommit(ctx, workspaceDir, repoURL, workBranch, publishSHA, existingTip, auth)`
6. Clear `PendingPublication` when `human_approval == "required"`.
7. Return `NodeOutcome{Status: StatusSucceeded, WorkBranch: workBranch, CommitSHA: publishSHA, ...}`.

## 3. SHA usage

| Operation | SHA |
| :--- | :--- |
| `PendingPublication.CommitSHA` / `PendingApproval.CommitSHA` / `ApprovalRecord` match | `finalCommitSHA` (unchanged) |
| `SquashCommitsSinceBase` head argument | `finalCommitSHA` |
| `BranchContainsSHA` target | `publishSHA` |
| `PushCommit` commit | `publishSHA` |
| `PushCommit` lease | `existingTip` |
| `NodeOutcome.CommitSHA` | `publishSHA` |

`finalCommitSHA` MUST NOT be pushed or reported as the publication commit.

## 4. Zero-change passthrough

When `finalCommitSHA == baseSHA` (or the trees are identical), the boundary returns
`(baseSHA, false, nil)`. No empty/synthetic commit is created; `publishSHA == baseSHA` and the
existing read-only worker publication behavior is preserved.

## 5. Fail-closed semantics

- Invalid `baseSHA`/`headSHA`: error.
- `baseSHA` not an ancestor of `headSHA`: error.
- Git plumbing failure: error.
- Any error aborts before branch registration and push; the node reports `StatusFailed`.
- The squash never mutates `workspaceDir`'s worktree, index, or `HEAD`.
- `sofa/ckpt/<run>/<node>/e<epoch>` is never rewritten or reset.

## 6. Idempotence

For a fixed `(baseSHA, finalCommitSHA, message)`, repeated calls MUST return the same
`publishSHA`, so a crash between squash and push resumes into the idempotent
`existingTip == publishSHA` path without duplicate pushes.
