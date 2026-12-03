# Data Model — Slice 054b `serialized_worker` runtime

## 1. Persisted RunActor state

### 1.1 `nodeStateRecord` additions

| Field | Type | JSON key | Meaning |
|---|---|---|---|
| `InitialRepoURL` | `string` | `initial_repo_url` | Upstream URL resolved on first readiness; the chain's permanent origin. |
| `InitialRef` | `string` | `initial_ref` | Upstream ref (`branch`/`tag`) resolved on first readiness; slice 0's `BasedSource` and the empty-chain pass-through `WorkBranch`. |
| `InitialBaseSHA` | `string` | `initial_base_sha` | Upstream commit SHA resolved on first readiness; slice 0's `BaseSHA` and the empty-chain pass-through `CommitSHA`. |

These three fields are written **exactly once** (first readiness) and are **never cleared** by
rerun/cascade resets, so a cold start can always re-derive slice 0's baseline.

### 1.2 Reused `nodeStateRecord` fields

| Field | Parent (`Kind == "serialized_worker"`) | Slice instance (`Kind == "worker"`) |
|---|---|---|
| `Address` | `serialized_worker.<name>` | `serialized_worker.<name>[<slice>]` |
| `CanonicalAddress` | `serialized_worker.<name>` | `dynamicInstanceCanon(parent, <slice>)` |
| `Kind` | `"serialized_worker"` | `"worker"` |
| `ModulePath` | enclosing module prefix | enclosing module prefix |
| `ParentDynamicAddr` | `""` | `serialized_worker.<name>` |
| `DynamicKey` | `""` | `<slice>` (the `name` of the workers element) |
| `CurrentEpoch` | `0` — **never** allocated; no NodeActor is ever started | normal worker epochs, bumped by `prepareWorkerDispatchLocked`/reset RPCs |
| `DynamicExpanded` | `true` once the ordered list has been evaluated | unused |
| `DynamicKeys` | ordered slice names `[item_0.Name … item_{N-1}.Name]` (declaration order, never sorted) | unused |
| `DynamicElements` | opaque `WireValue` of each element (when encodable) | unused |
| `Status` | aggregate: `PENDING` → `RUNNING`/`WAITING_HUMAN` → `SUCCEEDED` | per-slice lifecycle |
| `RepoURL` | final slice's repo URL once the chain succeeded | dispatch repo URL |
| `WorkBranch` | final slice's published branch once the chain succeeded (`InitialRef` for the empty chain) | `git.WorkBranchName(runID, instCanon)` (never the predecessor's branch) |
| `CommitSHA` | final slice's published commit once the chain succeeded (`InitialBaseSHA` for the empty chain) | published commit (merge SHA after a merged trap) |
| `AfterSteps` / `AfterChainResolved` / `AfterChainArmed` | always empty / false (the parent has no chain) | inherits the element's `after` chain |
| `SerializedWorkers` | — | — |

### 1.3 Instance resolution rules

1. Instance canonical: `dynamicInstanceCanon(parentCanon, key)` → `"<parentCanon>[<key>]"`.
2. Instances are created only once per key (idempotent on the persisted records).
3. Instance `Kind` is `"worker"`, so all existing worker paths (dispatch, events, merge candidates,
   rerun `case "worker"`) apply without changes.
4. Slice order is **always** `DynamicKeys` order. Nothing in this slice sorts a serialized key list.

## 2. Apply-time runtime value (`vars["serialized_worker"][<name>]`)

Exactly 8 keys:

```hcl
{
  address       = "serialized_worker.<name>"
  kind          = "serialized_worker"
  name          = "<name>"
  url           = "<initial upstream url>"          # unknown when unresolvable
  work_branch   = <string|unknown>                  # unknown until the whole chain SUCCEEDED
  commit_sha    = <string|unknown>                  # unknown until the whole chain SUCCEEDED
  workers       = map(object({
    address     = "serialized_worker.<name>[<slice>]"
    kind        = "worker"
    name        = "<slice>"
    url         = <string|unknown>
    work_branch = <string|unknown>                  # unknown until that slice SUCCEEDED
    commit_sha  = <string|unknown>                  # unknown until that slice SUCCEEDED
  }))
  work_branches = list(string)                      # unknown whole list before dispatch;
                                                    # unknown elements until each slice SUCCEEDED;
                                                    # ordered exactly like `workers`
}
```

- Before dispatch: `work_branch`, `commit_sha`, `workers`, `work_branches` are all wholly unknown.
- After the chain succeeds: `work_branch`/`commit_sha` equal the **last slice's** published pair (which
  already carries `merge_commit_sha` when the last slice's `after` merged a PR).
- `work_branches[i]` is slice `i`'s published work branch, in declaration order.
- `url` is the initial upstream URL: `SerializedWorkerRuntimeResult.URL` → `InitialURL` → the plan's
  `url` attribute → `upstreamURLValue(node.Config)`.

## 3. `SerializedWorkerRuntimeResult` (applyeval)

```go
type SerializedWorkerRuntimeResult struct {
    Address      string
    Name         string
    URL          string
    InitialURL   string
    WorkBranch   string
    CommitSHA    string
    WorkBranches []string
    Workers      map[string]WorkerRuntimeResult
    Completed    bool
}
```

`WorkBranches` carries the ordered per-slice branches; `Workers` maps slice name → reused
`WorkerRuntimeResult` (address `"<parent>[<slice>]"`, name `<slice>`, published
`(WorkBranch, CommitSHA)`).

## 4. `SerializedWorkerEval` (applyeval)

```go
type SerializedWorkerEval struct {
    Address   string
    Name      string
    URL       string
    Ref       string
    CommitSHA string
    Workers   []NamedWorkerEval
}

type NamedWorkerEval struct {
    Name   string
    Config workerspec.Config
}
```

`URL`/`Ref`/`CommitSHA` come from `evalApplyUpstream` (so `upstream_expr` is re-evaluated and an
`upstream = source.project` reference yields the pinned source SHA). `Workers` preserves the
declaration order of `workers`.

## 5. `NodeRunSummary` additions (RunActor API)

| Field | Type | JSON key |
|---|---|---|
| `InitialRepoURL` | `string` | `initial_repo_url,omitempty` |
| `InitialRef` | `string` | `initial_ref,omitempty` |
| `InitialBaseSHA` | `string` | `initial_base_sha,omitempty` |
| `WorkBranches` | `[]string` | `work_branches,omitempty` |
| `SerializedWorkers` | `map[string]SerializedSliceSummary` | `serialized_workers,omitempty` |

`SerializedSliceSummary` is `{address, status, work_branch, commit_sha}` (`lower_snake_case` JSON
keys), so a dashboard can render the rolling chain without new endpoints.

## 6. Invariants

1. The parent `serialized_worker` record never gets a `NodeActor` (`startCalls == 0`).
2. The parent `WorkBranch` is only ever the **last slice's** branch, and only after the whole chain
   succeeded.
3. `DynamicKeys` order is the declaration order of `workers`; it is never mutated after first
   expansion except by an explicit rerun/reset.
4. `Initial*` fields are immutable after first readiness.
5. Exactly one slice may be in `QUEUED_SLOT`/`RUNNING`/`WAITING_HUMAN` at any instant.
