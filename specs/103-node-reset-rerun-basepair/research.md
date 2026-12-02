# Research: `NodeActor.ResetForRerun` Base-Pair Atomicity

**Feature**: `103-node-reset-rerun-basepair`

## R1 — Where the pair is written and cleared today

Investigated `internal/actor/node/actor.go`:

- `AdvanceForRework` (~L497-605) writes the pair from `req.BaseSHA` / `req.BasedSource`, treating
  either explicit value as a base change (clears `Checkpoints` / `QCLedgerSnapshot` when
  `baseChanged`). It does **not** clear on blank input; that is correct for its contract (a rework
  always pins a fresh base).
- `mergeDispatchSpec` (~L1866-1930) overlays non-blank `req.BasedSource` / `req.BaseSHA` onto the
  cloned previous spec. Because it only overwrites non-blank fields, a torn pair produced upstream
  is preserved verbatim — hence the fix must happen at the clear sites, not here.
- `ResetForRerun` (~L610-700) clears only `BaseSHA` inside `if req.ClearBaseSHA { … }`, then applies
  explicit values. That is the sole defect this slice addresses.

**Decision**: add `state.Dispatch.BasedSource = ""` to the existing `ClearBaseSHA` block. No new
helper, no reordering, no change to epoch/lease/abort/interjection/card logic.

## R2 — Persistence atomicity

`saveStateLocked` performs `sm.Set(ctx, nodeStateKey, state.clone())` followed by `sm.Save(ctx)`
inside the actor mutex. `memoryStateManager.Save` moves the staged document into `persisted` under a
single lock. Therefore a single `ResetForRerun` call can never persist a half-cleared pair as long
as both assignments occur in the same in-memory mutation — which is exactly the plan. No extra
transaction or staged-write machinery is needed.

`nodeStateKey = "node_actor_v1"` and `persistedNodeState.Dispatch` carries
`json:"dispatch,omitempty"`, so a test may decode the raw document with a minimal struct:

```go
var doc struct {
    Dispatch *node.DispatchSpec `json:"dispatch"`
}
```

## R3 — Precedence semantics of `ResetForRerunReq`

Ordering in the existing code is: optional clear → explicit `BaseSHA` → explicit `BasedSource`.
Keeping that order yields the required three post-states (see `contracts/reset-for-rerun-basepair.md`):

| Request | Post-state |
| :--- | :--- |
| `ClearBaseSHA: true` + both explicit | `(explicitBasedSource, explicitBaseSHA)` |
| `ClearBaseSHA: true` + only `BaseSHA` | `("", explicitBaseSHA)` — stale source dropped |
| `ClearBaseSHA: false`, no explicit | previous pair preserved byte-for-byte |

## R4 — Test harness capabilities

`internal/actor/node/node_test.go` already provides:

- `newTestRig(t, runID, nodeAddr)` wiring a `memoryStateManager`, fake dispatcher/slot/reminder
  fakes, and a direct `ClientStub`;
- `baseStartReq` pinning `BasedSource: "main"`, `BaseSHA: sha1`;
- `sha1` / `sha2` constants;
- `TestNodeActor_BranchLedgerSyncAndReworkRerun` as the canonical StartOrResume → AdvanceForRework →
  ResetForRerun sequence.

`memoryStateManager` keeps two maps: `staged` (writes pending `Save`) and `persisted` (committed).
Its `Get` consults `staged` **before** `persisted`, so `rig.sm.Get(ctx, "node_actor_v1", &doc)`
alone is not sufficient evidence of a committed write: a reset that stages the correct pair but
never calls `Save` would still satisfy a `Get`-based assertion, and a broken reset that saves a
half-cleared pair before saving the final pair would also pass.

The delivered tests therefore bypass `Get`:

- `readCommittedDispatch` locks the manager, reads `persisted["node_actor_v1"]` directly, asserts
  the key exists and that `len(staged) == 0`, then unmarshals that raw committed JSON;
- `resetForRerunAndReadCommitted` additionally asserts an exact `+1` `SaveCount` delta across the
  `ResetForRerun` call, so exactly one state write is proven per reset.

Together they assert (a) the pair is committed, (b) nothing remains staged, and (c) exactly one
write occurred — the actual persistence surface of this slice.

## R5 — Alternatives rejected

- **Clearing in `AdvanceForRework` / `mergeDispatchSpec`**: out of scope and would break rework
  pinning semantics (blueprint §2.1 keeps an already-pinned pair aligned rather than dropping it).
- **Adding a `clearDispatchBasePair` helper**: only one call site after the fix; a helper would be
  noise. Kept as an optional refactor only if a second site appears in this file.
- **Changing `ResetForRerunReq` JSON/schema**: no new fields; `BaseSHA` / `BasedSource` already
  exist and are already applied after the clear.
