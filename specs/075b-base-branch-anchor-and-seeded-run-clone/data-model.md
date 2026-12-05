# Data model 075b

## `git.BranchKind` (extended)

| Value | Origin | Notes |
| --- | --- | --- |
| `work_branch` | existing | `sofa/work/<run>/<node>` |
| `checkpoint_branch` | existing | `sofa/ckpt/<run>/<node>/e<epoch>` |
| `merge_branch` | existing | Run-exclusive merge target branch |
| `base_branch` | **new** | `sofa/base/<run>/<node>` anti-GC anchor |

## `git.BranchEntry` (unchanged struct, new kind)

| Field | Type | Meaning |
| --- | --- | --- |
| `repo_url` | string | normalized remote URL |
| `branch` | string | managed branch name |
| `base_sha` | 40-hex | commit the branch was created from / anchored at |
| `kind` | `BranchKind` | lifecycle role |
| `owner_node` | string | canonical node address |
| `epoch` | uint64 | owner epoch at registration |
| `registered` | bool | always true for live entries |

Base-branch rules: identical `(repo_url, branch, base_sha)` is a no-op; a different `base_sha`
requires `epoch > entry.epoch`; otherwise `ErrBranchOwnershipConflict`-style rejection text is
returned.

## `git.BranchAnchorSpec` (new)

```go
type BranchAnchorSpec struct {
    CommitSHA    string `json:"commit_sha"`
    TargetBranch string `json:"target_branch"`
}
```

Validation: `CommitSHA` must satisfy `IsValidCommitSHA`; `TargetBranch` must normalize to one of
`sofa/base/`, `sofa/work/`, `sofa/ckpt/`.

## `node.ReusedNodeOrigin` (new)

| Field | Type | Meaning |
| --- | --- | --- |
| `source_run_id` | string | Run the node was cloned from |
| `source_epoch` | uint64 | Succeeded epoch of the source node |

Persisted inside `persistedNodeState.reused_from` and projected by `GetState`.

## `node.SeedReusedNodeReq` / `SeedReusedNodeResp` (new)

Request fields: `run_id`, `node_addr`, `based_source`, `base_sha`, `commit_sha`, `result`,
`artifacts`, `reused_from`. Response: `seeded`, `already_seeded`, `epoch`, `status`.

State transition:

```
pristine (no dispatch, no outcome, no checkpoints)
  → SeedReusedNode
  epoch=1, status=SUCCEEDED, outcome{work_branch, commit_sha, result_json, artifacts}, reused_from
  → SeedReusedNode (repeat)
  no-op (already_seeded=true)
  → ResetForRerun
  epoch=2, status=PENDING, outcome=nil, reused_from=nil, checkpoints=nil
```

## `run.StartRunReq` (extended, all optional)

| Field | Type | Meaning |
| --- | --- | --- |
| `lineage` | `*DivergeLineage` | parent Run / diverged node / base mode |
| `seeded_nodes` | `map[string]SeededNodeSpec` | canonical node addr → reused outcome |
| `seeded_artifacts` | `map[string]artifact.PublishedArtifact` | artifacts cloned into the new Run |
| `seeded_ledger_entries` | `[]git.BranchEntry` | anchors and managed branches to re-register |
| `pinned_node_bases` | `map[string]PinnedBaseSpec` | dispatch base of the diverged start node |

## `run.DivergeLineage`

| Field | Type | Meaning |
| --- | --- | --- |
| `parent_run_id` | string | Run diverged from |
| `diverged_from_node` | string | Canonical node the divergence starts at |
| `base_mode` | string | caller-selected base mode (opaque to this slice) |

Persisted on `persistedRunState.lineage`, projected on `GetRunStateResp.lineage`.

## `run.SeededNodeSpec`

Mirrors the persisted `nodeStateRecord` fields a reused node needs: `status`, `based_source`,
`base_sha`, `repo_url`, `work_branch`, `commit_sha`, `result`, `artifacts`,
`external_merged_branch`, `external_merged_sha`, `dynamic_expanded`, `dynamic_keys`,
`dynamic_elements`, `module_outputs`, `target_branch`, `latest_target_sha`, `reused_from`, plus
`kind`, `address`, `parent_dynamic_addr` for addresses absent from the plan snapshot (expanded
`dynamic_worker` children).

## `run.PinnedBaseSpec`

| Field | Type | Meaning |
| --- | --- | --- |
| `based_source` | string | ref the divergence base was read from |
| `base_sha` | 40-hex | exact commit to dispatch from |
| `repo_url` | string | optional source override |

`StartRun` copies the pair into `nodeStateRecord.BaseSHA/BasedSource` so
`resolveWorkerBasePair` locks it at dispatch.
