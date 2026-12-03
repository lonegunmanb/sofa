# Contract: `merge` HCL block rejects `target_branch`

## Frozen rejection

```hcl
merge "integrate" {
  upstream      = source.project
  target_branch = "main"          # rejected
  sources       = [worker.w1]
}
```

Plan-time error (exact substring):

```
unsupported argument "target_branch" in merge block
```

`target_branch = null` is rejected with the same message — there is no compatibility
escape hatch. The rejection is produced by `golden` block decoding via
`validateMergeSchema` (unknown-attribute path); no custom check is added.

## Managed target invariant

Every accepted `merge` node integrates onto:

```
git.WorkBranchName(runID, mergeNodeCanonicalAddr)
```

e.g. `sofa/work/run-1/merge_integrate_<hash>`. Promotion to a shared trunk is expressed
exclusively through `after = [action.github_pr...]` or `preserve` + an external process.
