# Data Model: Async Git and Task Executor

## PendingGitOpRecord

Persisted at `nodeStateRecord.PendingGitOp`. **Never** contains a credential value.

| Field | Type | JSON | Description |
|-------|------|------|-------------|
| Token | string | `token` | UUID idempotency token of the outstanding dispatch |
| NodeEpoch | uint64 | `node_epoch` | Node epoch captured at dispatch; a callback for another epoch is stale |
| RepoURL | string | `repo_url` | Repository the op runs against |
| Ref | string | `ref` | Branch/tag to resolve, or the anchor ref to publish |
| BaseSHA | string | `base_sha,omitempty` | Commit the anchor publishes (`PUBLISH_ANCHOR` only) |
| ExpectedOldSHA | string | `expected_old_sha,omitempty` | Compare-and-swap lease for the anchor push |
| TokenRef | *string | `token_ref,omitempty` | Config key name of the token (no value) |
| SSHKeyRef | *string | `ssh_key_ref,omitempty` | Config key name of the SSH key (no value) |
| StartedAt | time.Time | `started_at` | Lease origin; used with `gitOpInFlightGrace` |

### Invariants

- `Token != ""`; `NodeEpoch >= 1`; `Kind` is recoverable from the queued request but not stored, so
  it is carried in `GitTaskRequest`/`GitTaskResultReq` and matched against the record via
  `(RepoURL, Ref, BaseSHA)`.
- At most one pending op per node.
- A record older than `gitOpInFlightGrace` (35s) is expired and may be replaced by a fresh token.
- The record MUST NOT contain any field populated from `ConfigManager.ResolveForNode.Values`.

## GitTaskRequest (dispatcher input)

`RunID`, `Namespace`, `RunOverrides`, `NodeAddr`, `Kind`, `Token`, `RepoURL`, `Ref`, `BaseSHA`,
`ExpectedOldSHA`, `TokenRef`, `SSHKeyRef`. Built only from actor-owned (non-secret) data.

## GitTaskResultReq / GitTaskResultResp

```go
type GitTaskResultReq struct {
    RunID        string     `json:"run_id"`
    NodeAddr     string     `json:"node_addr"`
    Kind         GitOpKind  `json:"kind"`
    Token        string     `json:"token"`
    Ref          string     `json:"ref,omitempty"`
    BaseSHA      string     `json:"base_sha,omitempty"`
    ResolvedSHA  string     `json:"resolved_sha,omitempty"`
    ErrorMessage string     `json:"error_message,omitempty"`
    OccurredAt   time.Time  `json:"occurred_at,omitempty"`
}

type GitTaskResultResp struct {
    Accepted     bool             `json:"accepted"`
    IgnoredStale bool             `json:"ignored_stale,omitempty"`
    RunStatus    RunStatus        `json:"run_status"`
    NodeStatus   node.NodeStatus  `json:"node_status,omitempty"`
    ErrorCode    string           `json:"error_code,omitempty"`
    ErrorMessage string           `json:"error_message,omitempty"`
}
```

## TrapPollResultReq / TrapPollResultResp

```go
type TrapPollResultReq struct {
    RunID        string                   `json:"run_id"`
    HostNodeAddr string                   `json:"host_node_addr"`
    Epoch        uint64                   `json:"epoch"`
    StepIndex    int                      `json:"step_index"`
    Token        time.Time                `json:"token"`
    Reason       string                   `json:"reason,omitempty"`
    Request      daemon.PollTrapRequest   `json:"request"`
    Response     *daemon.PollTrapResponse `json:"response,omitempty"`
    ErrorMessage string                   `json:"error_message,omitempty"`
}

type TrapPollResultResp struct {
    Accepted     bool      `json:"accepted"`
    IgnoredStale bool      `json:"ignored_stale,omitempty"`
    RunStatus    RunStatus `json:"run_status"`
    ErrorCode    string    `json:"error_code,omitempty"`
    ErrorMessage string    `json:"error_message,omitempty"`
}
```

`Request` carries the stamped `ProcessID`/`HostNodeAddr` the reply is fenced against, so
`trapPollReplyMatches` is unchanged.

## dispatchCallOutcome

Transient (never persisted) per-index result of a concurrent dispatch batch:

```go
type dispatchCallOutcome struct {
    resp *node.StartOrResumeResp
    err  error
}
```

## State Transitions

### Git-suspended node

```
PENDING ──plan: external ref/anchor needed──► PENDING + PendingGitOpRecord
PENDING + PendingGitOpRecord ──OnGitTaskResult(success)──► PENDING (record cleared)
PENDING + PendingGitOpRecord ──OnGitTaskResult(error)────► FAILED (run FAILED)
PENDING + PendingGitOpRecord ──cascade reset─────────────► PENDING (record cleared)
PENDING (anchor published) ──Reconcile──► QUEUED_SLOT → dispatch
```

### Merge 0-candidate

```
PENDING + BaseSHA ──async anchor unpublished──► PENDING (PUBLISH_ANCHOR queued)
PENDING ──OnGitTaskResult(PUBLISH_ANCHOR)──► PENDING + BaseAnchorPublished=true
PENDING + BaseAnchorPublished ──Reconcile──► SUCCEEDED (CommitSHA=BaseSHA)
```

### Serialized coordinator

```
PENDING, DynamicExpanded=false, InitialBaseSHA=""
  ──plan: GitOpResolveInitialRef queued──► unchanged (no slice expansion)
  ──OnGitTaskResult(RESOLVE_INITIAL_REF)──► InitialBaseSHA=sha
  ──Reconcile──► DynamicExpanded=true + slice 0 PENDING→QUEUED_SLOT
```

### Dispatch write-back

```
resp.Epoch > rec.CurrentEpoch          → adopt epoch and status
resp.Epoch == rec.CurrentEpoch:
    rec.Status ∈ {PENDING, QUEUED_SLOT} → adopt status
    otherwise                          → keep status (monotonic, never regress)
resp.Epoch < rec.CurrentEpoch          → ignore status (stale response)
error / not accepted                   → QUEUED_SLOT→PENDING only, record error, never fail run
```

### After-step callback

```
a.mu: mutate step/host/run → snapshot → saveStateLocked → unlock
      → mirrorAfterSteps (5s ctx)
      → publish node/run projection
      → async: wakeReconcileAsync("after_step") | legacy: inline Reconcile
```
