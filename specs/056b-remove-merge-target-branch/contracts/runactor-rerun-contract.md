# Contract: RunActor `RerunNode` external-merge refusal

## Refusal shape

When `RerunNode` covers a node (or a transitive downstream node, including
`dynamic_worker` / `serialized_worker` children) whose commit was **confirmed merged
externally** by a `github_pr` trap / `after_step` (`ExternalMergedBranch` or
`ExternalMergedSHA` set), the actor returns:

```json
{
  "accepted": false,
  "run_status": "<current>",
  "error_code": "CONFLICT",
  "error_message": "node <addr> was merged externally into <branch> @ <sha> and is irreversible"
}
```

## Decode

```go
err := run.DecodeRerunNodeError(resp, nil)
// errors.Is(err, run.ErrRunConflict) == true
```

## Invariants

- The merged slice's `CommitSHA` is never mutated by a refused rerun.
- A merge into the Run-exclusive managed branch is **never** refused: the cascade always
  `CancelByRun` + `resetMergeRecordForCascade` (`MergeEpoch++`) so the merge is rebuilt.
- No `ALREADY_MERGED_SHARED_BRANCH` code is ever emitted.
