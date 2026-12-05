# Contract — `?node=` deep-link focus

## URL shape
`/runs/{encodeURIComponent(run_id)}?node={encodeURIComponent(canonical_addr)}`

`router.ts` is consumed read-only (`currentRoute.nodeAddr`, `replaceRunNodeQuery`,
`buildRunNodeShareUrl`).

## Focus sequence
1. Watch `() => [currentRoute.value.nodeAddr, (run.value?.nodes ?? []).length]`.
2. Ignore an empty address or one not present in `run.nodes` (compare `canonical_address` **or**
   `address`); the nodes-length dependency makes payload arrival retry the match.
3. Set `focusedNodeAddr` to the canonical address and add it to `expandedNodeAddrs` (replace the Set so
   `DagCanvas` re-lays out).
4. `await nextTick()` — the expanded card geometry must exist — then
   `dagCanvasRef.value?.focusNode(addr, true)`.
5. Never write the address back into history during this automatic pass (no feedback loop).

## Interactions that set the address
| Interaction | URL update | Expansion |
| --- | --- | --- |
| node card click (desktop) | `replaceRunNodeQuery(runId, addr)` | legacy drawer opens; auto canvas expand is suppressed |
| `展开输出` toggle | unchanged | adds/removes the node from `expandedNodeAddrs` |
| active beacon click | `replaceRunNodeQuery(runId, addr)` | focused + expanded |
| `轮巡运行中` | `replaceRunNodeQuery(runId, nextRunning)` | focused + expanded |
| `#URL` on a card / `复制深链` | `replaceRunNodeQuery` | unchanged |
| deep-link input submit | parse `node=`, focus + expand | focused + expanded |
| node click (`< 768px`) | `replaceRunNodeQuery` | mobile bottom sheet instead of canvas expansion |
