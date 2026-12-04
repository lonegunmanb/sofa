# Contract: `ListDecisions`

Package: `internal/actor/run`. Signature unchanged:

```go
func (a *RunActor) ListDecisions(ctx context.Context, req *ListDecisionsReq) (*ListDecisionsResp, error)
```

## Request

```go
type ListDecisionsReq struct {
    NodeAddr string                  `json:"node_addr,omitempty"` // optional scope
    Status   node.DecisionCardStatus `json:"status,omitempty"`    // "" = all, "PENDING" pruned
}
```

## Algorithm

1. **Locked read (short)**: capture `runID`, `slices.Clone(st.TrapDecisions)`, and the candidate
   worker addresses from `st.Nodes` where kind ∈ `{worker, dynamic_worker, serialized_worker}`.
   Release `a.mu` before any RPC.
2. **`NodeAddr` scope**: when `req.NodeAddr != ""`, keep only that address and return its cards
   plus the trap cards already scoped to it (early-return behavior preserved).
3. **Prune**: when `req.Status == node.DecisionStatusPending`, keep only workers whose persisted
   status is `WAITING_HUMAN` or `PAUSED`. Every other status (`PENDING`, `RUNNING`,
   `QUEUED_SLOT`, `SUCCEEDED`, `FAILED`, …) is skipped entirely — no RPC.
4. **Fan-out**: `errgroup.Group` with `SetLimit(8)`; each goroutine calls
   `NodeController.GetNodeState(ctx, runID, addr)` and writes only into its own
   index-addressed slot of a pre-sized `[]*GetNodeStateResp`. Any error is returned by
   `g.Wait()`; the first non-nil error aborts the fan-out.
5. **Merge**: collect clone-copied `Cards` in index order, append the cloned trap cards.
6. **Sort**: by `(NodeAddr, CardID)` ascending for determinism.

## Invariants

- Exactly one `GetNodeState` per queried worker address; zero for pruned workers.
- `TrapDecisions` are never fetched over RPC (they live on the `RunActor`), and the response never
  aliases `st.TrapDecisions`.
- Empty `Status` reproduces pre-076a behavior: every worker is queried and all historical answered
  cards are returned.
- The fan-out never holds `a.mu`.

## Test evidence

`TestListDecisionsPrunesByWorkerStatus` — 10 `SUCCEEDED` + 5 `PENDING` + 1 `WAITING_HUMAN` +
1 `PAUSED` workers with a counting `NodeController`: `Status=PENDING` ⇒ exactly 1 `GetNodeState`
call (the `WAITING_HUMAN` one, plus the `PAUSED` one ⇒ 2) and only those cards returned;
`Status=""` ⇒ 17 calls and the historical cards still present.
