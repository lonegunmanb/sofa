# Contract — `SeedReusedNode` (NodeActor RPC)

## Go API

```go
type ReusedNodeOrigin struct {
    SourceRunID string `json:"source_run_id"`
    SourceEpoch uint64 `json:"source_epoch"`
}

type SeedReusedNodeReq struct {
    RunID       string                       `json:"run_id"`
    NodeAddr    string                       `json:"node_addr"`
    BasedSource string                       `json:"based_source,omitempty"`
    BaseSHA     string                       `json:"base_sha,omitempty"`
    CommitSHA   string                       `json:"commit_sha,omitempty"`
    Result      *string                      `json:"result,omitempty"`
    Artifacts   []artifact.PublishedArtifact `json:"artifacts,omitempty"`
    ReusedFrom  ReusedNodeOrigin             `json:"reused_from"`
}

type SeedReusedNodeResp struct {
    Seeded        bool       `json:"seeded"`
    AlreadySeeded bool       `json:"already_seeded,omitempty"`
    Epoch         uint64     `json:"epoch"`
    Status        NodeStatus `json:"status"`
}
```

Reached through `run.NodeController.SeedReusedNode(ctx, runID, canonicalNodeAddr, req)`.

## Preconditions

- The target actor is a pristine node: no `Dispatch`, no `Outcome`, no `Checkpoints`, no
  `LeaseID`, and `Status` is `PENDING` or empty.
- `req.RunID` / `req.NodeAddr`, when present, must match the actor identity; a mismatch is an
  `invalid input` error (never a silent write to another Run's node).

## Postconditions

| Field | Value |
| --- | --- |
| `current_epoch` | `1` (unchanged if already ≥ 1) |
| `status` | `SUCCEEDED` |
| `outcome.status` | `succeeded` |
| `outcome.work_branch` | `git.WorkBranchName(req.RunID, req.NodeAddr)` |
| `outcome.commit_sha` | `req.CommitSHA` |
| `outcome.result_json` | raw JSON from `req.Result` (string-quoted when not valid JSON) |
| `outcome.artifacts` | cloned `req.Artifacts` |
| `reused_from` | cloned `req.ReusedFrom` |

State is persisted with exactly one state write per successful seed.

## Idempotency

A second call on the seeded actor is a no-op: it returns
`{seeded:false, already_seeded:true, epoch:1, status:SUCCEEDED}` and performs **zero** state
writes. A node that already executed (`RUNNING`, `WAITING_HUMAN`, `SUCCEEDED` from a real run,
`FAILED`, or with checkpoints) is never overwritten; the call returns `seeded:false` with the
current epoch/status.

## Rerun

`ResetForRerun` on a seeded node:

- `current_epoch`: `1 → 2`
- `status`: `PENDING`
- `outcome`, `checkpoints`, `last_error`, decision cards: cleared (existing reset semantics)
- `reused_from`: `nil`

The node then dispatches normally from the base SHA supplied by the rerun request.
