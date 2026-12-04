# Research: 076a Actor DAG Topology, State Cache, ListDecisions Pruning

## R1. SDK cold-load double read and double decrypt

`github.com/dapr/go-sdk@v1.16.0/actor/state/state_manager.go`:

- `stateManagerCtx.Contains` → `stateAsyncProvider.ContainsContext` → `client.GetActorState`, then
  returns `len(result.Data) > 0`. Result bytes are discarded and never cached.
- `stateManagerCtx.Get` on a cache miss → `LoadContext` → **another** `client.GetActorState`, then
  `stateSerializer.Unmarshal`.

Therefore the `RunActor` `loadStateLocked` pattern (`sm.Contains` then `sm.Get`) executes two
`GetActorState` RPCs per cold activation. On the local Dapr runtime each call reads the actor state
store and performs AES-256-GCM decryption, so the duplicate cost is both RPC and crypto.

## R2. `Contains` is a full read, not a metadata probe

`ContainsContext` calls `GetActorState` (no metadata-only API) and only reports `len(Data) > 0`.
The cached manager reuses those bytes for the following `Get`, which is the whole point of the
implementation.

## R3. `Get` on a missing key poisons the tracker

SDK `Get` stores `&ChangeMetadata{Kind: None, Value: reply}` **before** returning the load error.
A later SDK `Contains` then sees the tracker entry and reports `true` for a key that does not
exist. The replacement must record `absent[key]` and never insert a zero value on empty `Data`.

## R4. `ApplyContext` only marshals `Add`

`state_async_provider.go` marshals `stateChange.value` only when `changeKind == Add` and reuses the
`value` buffer for later operations. Since `Add` and `Update` share the string `"upsert"`,
`Update` reuses a stale buffer (an actual SDK bug). The new manager must `json.Marshal` every
add/update value itself. The actor codec is JSON
(`actor/codec/constant.DefaultSerializerType == "json"`), so `encoding/json` is byte-compatible.

## R5. Transaction operation shape

`Save` must build `[]*daprclient.ActorStateOperation{OperationType, Key, Value, TTLInSeconds}` and
call `client.SaveStateTransactionally(ctx, actorType, actorID, ops)`. `OperationType` strings are
`"upsert"` for add/update and `"delete"` for remove. `TTLInSeconds` is `*int64` (nil when unset).

## R6. `Contains` + `Get` RPC accounting

| Sequence | SDK RPCs | Cached manager RPCs |
|---|---|---|
| `Contains` then `Get` (cold) | 2 | 1 |
| `Get` (missing) then `Contains` | 2 (and false `true`) | 1 (authoritative `false`) |
| `Set` → `Save` → `Get` | 0 extra `GetActorState` | 0 extra `GetActorState` |

## R7. Fan-out bound

`golang.org/x/sync/errgroup` is already a direct dependency (`go.mod`). `SetLimit(8)` bounds
concurrent `GetNodeState` RPCs so a 1000-node run cannot open unbounded actor calls. Each goroutine
writes only its index-addressed slot; the group wait happens before collection, so no extra mutex
is needed.

## R8. Module dependency canonicalization

`planner/export.go` derives `NodeSpec.Dependencies` from `SofaConfig.GetAncestors(addr)` filtered
to `exportedAddrs`, i.e. plan-local addresses such as `worker.a`, `source.project`,
`module.sub`, `action.tool.publish`, `trap.human.review`. Child-module plans keep plan-local
addresses in `Dependencies`; `NodeSpec.CanonicalAddress` already carries the module path
(`module.sub.worker.a`) because `SofaConfig.CanonicalAddress` prefixes it. Seeding recurses with
`modulePrefix = canonicalForNode(moduleNode)`, so canonicalizing a dependency is either
`depSpec.CanonicalAddress` or `modulePrefix + "." + addr` — both equal `modulePrefix + "." + addr`
for well-formed child plans.

## R9. Node kinds that form the DAG

Only `worker`, `dynamic_worker`, `serialized_worker`, `merge`, `module`, `preserve` own a
`nodeStateRecord` and therefore an edge. `source`, `sandbox`, `harness`, `model_provider`,
`go_tool`, `external_tool`, `mcp_server`, `action`, `trap` are declarative resources that must be
filtered out, otherwise the canvas would draw edges to invisible nodes.

## R10. `ListDecisions` pruning basis

`NodeActor.GetNodeState` is the only source of worker-owned cards. A worker can hold a PENDING card
only while `WAITING_HUMAN`; a `PAUSED` worker is included because a pause can land while a card is
still open. `PENDING`, `RUNNING`, `QUEUED_SLOT`, `SUCCEEDED`, and `FAILED` workers cannot hold an
unanswered card that a dashboard must act on, so `Status == PENDING` skips them.

## R11. Snapshot immutability

`atomic.Pointer[GetRunStateResp]` hands the same struct to concurrent readers; returning it
directly would let one caller's `append`/`map` write corrupt another's view (and race). Every
return must therefore be a deep copy, matching the frozen invariant "snapshot never mutated".
