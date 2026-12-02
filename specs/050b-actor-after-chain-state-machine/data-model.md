# 050b — Data model

## 1. `AfterStepRecord` (RunActor, authoritative)

`internal/actor/run/types.go`:

| Field | Type | JSON | Notes |
|-------|------|------|-------|
| `Index` | `int` | `index` | 0-based position in the host `after` list, preserved from `applyeval.AfterStepSpec.Index` |
| `Address` | `string` | `address` | canonical action block address, e.g. `action.tool.list_files` |
| `Kind` | `string` | `kind` | reference kind; `action` today, `trap` from 051 |
| `Status` | `node.NodeStatus` | `status` | `PENDING` / `RUNNING` / `QUEUED_SLOT` / `SUCCEEDED` / `FAILED` |
| `Output` | `*WireValue` | `output` | typed action output (`cty` value + marks) once `SUCCEEDED` |
| `UpdatedURL` | `string` | `updated_url` | `url`/`pr_url` from the output (`actionUpdatedFields` semantics) |
| `UpdatedBranch` | `string` | `updated_branch` | `ref`/`head_branch` from the output |
| `UpdatedSHA` | `string` | `updated_sha` | `commit_sha`/`head_sha` from the output |
| `ErrorMessage` | `string` | `error_message` | set when `FAILED` |

Element shape is `after_steps[]` on the host node record:

```json
{
  "kind": "worker",
  "status": "RUNNING",
  "after_steps": [
    {"index":0,"address":"action.git_push.push","kind":"action","status":"SUCCEEDED",
     "output":{"type_json":...,"value_json":...},"updated_branch":"wip/x","updated_sha":"abc…"}
  ]
}
```

## 2. `nodeStateRecord` additions (RunActor)

| Field | Type | JSON | Notes |
|-------|------|------|-------|
| `AfterSteps` | `[]AfterStepRecord` | `after_steps,omitempty` | serial chain of the host |
| `AfterChainResolved` | `bool` | `after_chain_resolved,omitempty` | latch: the `after` list was already resolved for this host outcome, so an empty chain is not re-evaluated on every reconcile |
| `AfterChainArmed` | `bool` | `after_chain_armed,omitempty` | latch: the host finished its own work, so its chain may dispatch (see `research.md` R10) |

`AfterChainResolved` and `AfterChainArmed` are reset (together with `AfterSteps`) by the cascade
reset helpers, so a rerun re-resolves the chain.

`AfterChainArmed` exists because a `dynamic_worker` instance chain is resolved at **expansion**
time (the module-scoped `workers` value is only bound there) while the worker itself runs later;
dispatch therefore requires "resolved **and** armed", and arming only happens on the completion
path (`resolveAfterChainLocked`, `seedAfterChainsLocked`, instance completion hook).

## 3. States and transitions

`AfterStepRecord.Status`:

| From | Event | To |
|------|-------|----|
| — | chain seeded | `PENDING` |
| `PENDING` | `planAfterStepDispatchesLocked` (host armed, no `RUNNING` sibling, run not paused) | `RUNNING` |
| `RUNNING` | `OnAfterStepResult` success | `SUCCEEDED` |
| `RUNNING` | `OnAfterStepResult` failure | `FAILED` |
| `RUNNING` | `ResumeRun` | `PENDING` |
| any | cascade reset (`RerunNode`, fallback reset) | removed (`AfterSteps = nil`) |

`QUEUED_SLOT` is accepted as in-flight (`hasInFlightExecution`, `ResumeRun`) for parity with node
status semantics; this slice never assigns it.

Host record (`nodeStateRecord.Status`) while a chain is in progress:

| Situation | Host status |
|-----------|-------------|
| host outcome not yet reported | `PENDING` / `RUNNING` as today |
| outcome `SUCCEEDED`, chain empty | `SUCCEEDED` |
| outcome `SUCCEEDED`, chain non-empty | `RUNNING` until the chain settles |
| any step `FAILED` | `FAILED` |
| all steps `SUCCEEDED` | `SUCCEEDED` |

## 4. Persistence keys

| Store | Key | Delta |
|-------|-----|-------|
| RunActor | `run_actor_v1` | `nodes.<canonical>.after_steps`, `nodes.<canonical>.after_chain_resolved`, `nodes.<canonical>.after_chain_armed` |
| NodeActor | `node_actor_v1` | `after_steps` (mirror, best effort) |

## 5. NodeActor read-model mirror

`internal/actor/node/types.go`:

| Field | Type | JSON | Notes |
|-------|------|------|-------|
| `Index`,`Address`,`Kind`,`Status`,`UpdatedURL`,`UpdatedBranch`,`UpdatedSHA`,`ErrorMessage` | same as above | same as above | 1:1 mirror |
| `Output` | `json.RawMessage` | `output` | serialised `run.WireValue`; `node` cannot import `run` |

Requests:

- `RecordAfterStepsReq{AfterSteps []AfterStepRecord}` (`after_steps`).
- `RecordAfterStepsResp{Recorded int, Status NodeStatus}` (`recorded`, `status`).
- `GetNodeStateResp.AfterSteps []AfterStepRecord` (`after_steps,omitempty`).

`RecordAfterSteps` **replaces** the whole slice and persists; it is idempotent and does not check
epochs or statuses (read model only).

## 6. Authoritative vs mirror split

| Concern | RunActor (`GetRunState`) | NodeActor (`GetState`) |
|---------|--------------------------|------------------------|
| step dispatch, fencing, gating | authoritative | — |
| `worker` / `dynamic_worker` chain display | authoritative | mirror (best effort) |
| `merge` chain display | authoritative | no NodeActor exists |
| host branch/SHA application | authoritative | — |

`GetRunState` returns `NodeRunSummary.AfterSteps` (same element shape) so callers (050c) never have
to read a stale mirror.
