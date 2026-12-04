# Contract: Cached `actor.StateManagerContext`

Package: `internal/daprhost` — `state_manager.go`.

Constructor:

```go
func NewActorStateManager(actorType, actorID string, client daprclient.Client) actor.StateManagerContext
```

- `client == nil` → `nil` (unchanged; `components_test.go` relies on it).
- Real client → `*cachedStateManager` bound to `(actorType, actorID)` and that client instance.
- All methods are serialized by one `sync.Mutex`; none may call the client while holding it for
  longer than the single RPC they own.

## `Contains(ctx, key) (bool, error)`

| Precondition | Result | RPC |
|---|---|---|
| `key == ""` | `(false, error)` | 0 |
| `entries[key].kind == opRemove` | `(false, nil)` | 0 |
| `entries[key]` exists otherwise | `(true, nil)` | 0 |
| `absent[key]` | `(false, nil)` | 0 |
| otherwise | `GetActorState` | 1 |

Empty `Data` → record `absent[key]`, return `(false, nil)`. Non-empty → cache
`&trackedEntry{kind: opNone, rawBytes: slices.Clone(Data)}`, return `(true, nil)`.

## `Get(ctx, key, reply) error`

| Precondition | Result | RPC |
|---|---|---|
| `key == ""` | error | 0 |
| staged `opRemove` | error `state is marked for removal` | 0 |
| cached entry with `value != nil` | reflect-assign into `reply` | 0 |
| cached entry with raw bytes | `json.Unmarshal(rawBytes, reply)` | 0 |
| `absent[key]` | error `not found` | 0 |
| otherwise | `GetActorState` | 1 |

On a live miss with `len(Data) == 0`: record `absent[key]`, return an error, and **do not** cache
a zero value. On success: unmarshal into `reply`, cache `rawBytes = slices.Clone(Data)` with
`opNone`.

## `Add(ctx, key, value) error`

- Empty key → error.
- Staged `opRemove` → stage `opUpdate` with `value` (remove-then-add ⇒ update).
- Staged add/update/none → error `duplicate cached state`.
- `absent[key]` or a single `GetActorState` returning empty `Data` → stage `opAdd`, clear `absent`.
- Live non-empty state → error `duplicate state`.

## `Set(ctx, key, value) error` / `SetWithTTL(ctx, key, value, ttl)`

- Empty key → error; negative ttl → error.
- Fresh key (no entry, or entry is `opRemove`) → `opAdd`.
- Cached key → `opUpdate`.
- Stores `value`; clears `absent`.

## `Remove(ctx, key) error`

- Empty key → error.
- Staged `opAdd` → delete the entry (no-op on the store).
- Otherwise → `opRemove` (keeps the key tracked so `Contains` reports false).

## `Save(ctx) error`

- No pending `opAdd`/`opUpdate`/`opRemove` → return `nil`, **no** `SaveStateTransactionally`.
- Otherwise build one `*daprclient.ActorStateOperation` per change:
  - `opAdd`/`opUpdate` → `OperationType: "upsert"`, `Value: json.Marshal(value)`,
    `TTLInSeconds` when non-zero.
  - `opRemove` → `OperationType: "delete"`, `Value: nil`.
- Call `SaveStateTransactionally(ctx, actorType, actorID, ops)` exactly once.
- On error: leave all staging untouched (retry re-issues the same ops).
- On success: downgrade each entry to `opNone`, refresh `rawBytes` from the marshalled bytes, and
  drop removed entries.

## `Flush(ctx)`

Identical to the SDK: drop `opRemove` entries; every other entry becomes `opNone` (cached reads
survive `Flush`).
