# Data Model: Post-QC Squashed `work_branch` Publication

## Entities

### Squash request (in-process value, no persistence)

| Field | Type | Rules |
| :--- | :--- | :--- |
| `workspaceDir` | string | Non-empty; repository containing `baseSHA` and `headSHA`. Never mutated. |
| `baseSHA` | string | 40-char lowercase hex; must be an ancestor of `headSHA`. |
| `headSHA` | string | 40-char lowercase hex; the final checkpoint commit (`finalCommitSHA`). |
| `message` | string | Deterministic commit message from `formatSquashCommitMessage`; exactly one trailing newline. |

### Squash result

| Field | Type | Meaning |
| :--- | :--- | :--- |
| `squashedSHA` | string | `publishSHA`: the single commit pushed to `work_branch`; equals `baseSHA` when net-zero. |
| `squashed` | bool | `false` when the boundary short-circuited (equal head/base or identical trees). |

### `NodeOutcome` (existing, unchanged shape)

- `CommitSHA` now carries `publishSHA` (the squash result), not `finalCommitSHA`.
- `WorkBranch` remains `git.WorkBranchName(runID, nodeAddr)`.

### Approval artifacts (unchanged)

- `PendingPublication.CommitSHA` and `ApprovalTarget.CommitSHA` remain `finalCommitSHA` so human
  approval stays version-bound to the reviewed checkpoint.

## State Transitions

```
Work rounds ──► Checkpoints (ckpt branch: base..ckpt1..ckpt2..final)
                                   │
                          QC pass + final checkpoint push
                                   │
                        human_approval (required?) ── no ──► WaitingHuman
                                   │ yes (CommitSHA == final)
                        SquashCommitsSinceBase(base, final)
                                   │
                 ┌─────────────────┴─────────────────┐
          net-zero (returns base,false)       changed (returns publish,true)
                 │                                   │
        publish SHA = baseSHA               publish SHA = squashed commit
                 └─────────────────┬─────────────────┘
                       RegisterWorkBranch → BranchContainsSHA(publish)
                       → PushCommit(publish) → clear pending → Succeeded
```

The checkpoint branch is immutable throughout; only `work_branch` receives the squash.
