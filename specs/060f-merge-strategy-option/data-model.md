# Data Model: `merge.strategy` options

## MergeStrategy (internal/git)

```
MergeStrategy string
  StrategyRebase = "rebase"  // default
  StrategyMerge  = "merge"   // git merge --no-ff
  StrategySquash = "squash"  // git merge --squash + one commit

NormalizeMergeStrategy(raw string) MergeStrategy
  "" | whitespace -> StrategyRebase
  unknown         -> passthrough (rejected earlier at Plan)
```

## Config (internal/merge/spec)

| Field | Type | Default | Validation |
| --- | --- | --- | --- |
| `Strategy` | `string` | `"rebase"` | one of `rebase`, `merge`, `squash` |

## MaterializedMerge (internal/applyeval)

| Field | Type | Default |
| --- | --- | --- |
| `Strategy` | `string` | `"rebase"` when the plan config is empty |

## IntegrationOutcome (internal/git.RebaseOutcome, unchanged shape)

| Field | Meaning |
| --- | --- |
| `Conflicted` | true when the integration left conflicts and was rolled back |
| `TargetSHA` | target branch tip that was integrated onto |
| `RebasedSHA` | integrated HEAD (absent when conflicted; equals `TargetSHA` for a no-op squash) |
| `ConflictFiles` | sorted, deduplicated NUL-parsed unmerged paths |
| `Details` | trimmed git stdout/stderr evidence for rework |

## Propagation records

| Record | Field | JSON | Normalization |
| --- | --- | --- | --- |
| `merge.EnqueueCandidateReq` | `Strategy` | `strategy,omitempty` | run actor passes normalized value |
| `merge.CandidateTicket` | `Strategy` | `strategy,omitempty` | actor normalizes on enqueue |
| `daemon.RunMergeCandidateRequest` | `Strategy` | `strategy,omitempty` | copied from the ticket |
| `runner.MergeCandidateRequest` | `Strategy` | n/a | runner normalizes on execute |

## State transitions

Integration is a pure function of `(target SHA, candidate SHA, strategy)`:

```
rebase: target --replay(candidate commits)--> HEAD' (linear)
merge : target --merge --no-ff-------------> HEAD' (parents: target, candidate)
squash: target --squash+commit-------------> HEAD' or target (no net diff)
conflict: any strategy -> target (worktree clean, Conflicted=true)
```
