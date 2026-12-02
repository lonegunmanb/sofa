# Data Model: RunActor Cascade Resets Clear the Base Pair Atomically

**Feature**: `102-run-cascade-reset-basepair`
**Package**: `github.com/lonegunmanb/sofa/internal/actor/run`

## 1. `nodeStateRecord` — base pair fields (unchanged schema)

```go
type nodeStateRecord struct {
	...
	// BasedSource carries the resolved upstream ref (ResolvedUpstream.Ref); the legacy HCL attribute was removed in 045.
	BasedSource string `json:"based_source,omitempty"`
	BaseSHA     string `json:"base_sha,omitempty"`
	...
}
```

| Field | JSON key | Empty value | Meaning |
|---|---|---|---|
| `BasedSource` | `based_source` | omitted | ref the pinned commit must be reachable from (`git.PrepareWorkspace` fetches it) |
| `BaseSHA` | `base_sha` | omitted | commit the worker/merge workspace is checked out from |

Invariant: the two fields form one logical value, and **the atomic-clear guarantee below applies only
to the two cascade-reset branches this slice changes**, not to every writer of the record.

| Writer | Guarantee after it returns |
|---|---|
| `resetMergeRecordForCascade` | `BaseSHA == ""` **and** `BasedSource == ""` (both cleared) |
| `resetWorkerRecordForCascade(rec, true)` | `BaseSHA == ""` **and** `BasedSource == ""` (both cleared) |
| `resetWorkerRecordForCascade(rec, false)` | pass-through exception: neither field is written, so the pre-call pair survives byte-identical |
| `prepareWorkerDispatchLocked` / `OnMergeCandidateResult` / `reconcileMergeNodeLocked` / `NodeActor.ResetForRerun` | out of scope for this slice (slices 101 / 103); may leave `BaseSHA` set with `BasedSource` empty while re-deriving, and are neither constrained nor changed here |

The observed defect in scope is a persisted record whose base was cleared by one of the two
`clearBase=true` branches but whose `BasedSource` survived: `base_sha == ""` with
`based_source == "<old merge branch>"`. That combination must never be produced by these branches.

## 2. `persistedRunState.Nodes` (unchanged schema)

Cascade resets mutate only the two fields above plus the fields each helper already reset:

| Helper | Fields reset | Fields preserved |
|---|---|---|
| `resetMergeRecordForCascade` | `MergeEpoch++`, `Status=PENDING`, `BaseSHA`, `BasedSource` (new), `CommitSHA`, `LatestTargetSHA`, `ExpectedSources=nil`, `SourcesKnown=false`, `EnqueuedSources={}`, `ErrorMessage=""` | `TargetBranch`, `SharedTargetBranch`, `ReworkCounts`, `WorkBranch`, `RepoURL` |
| `resetWorkerRecordForCascade(rec, true)` | `Status=PENDING`, `BaseSHA`, `BasedSource` (new), `CommitSHA`, `Result=nil`, `Artifacts=nil`, `ErrorMessage=""` | `WorkBranch`, `RepoURL`, `CurrentEpoch`, `FallbackCounts`, `BoundInputs` |
| `resetWorkerRecordForCascade(rec, false)` | `Status=PENDING`, `CommitSHA`, `Result=nil`, `Artifacts=nil`, `ErrorMessage=""` | `BaseSHA`, `BasedSource` (**explicit exception**) |

## 3. New unexported helper

```go
func clearBasePair(rec *nodeStateRecord)
```

Pre: none. Post: `rec.BaseSHA == "" && rec.BasedSource == ""`. Pure in-memory, no persistence.
Called only by the two cascade reset helpers above.

## 4. Test-only projections

`persistedNodeBasePair(t, h, addr) (baseSHA, basedSource string)` unmarshals the raw `run_actor_v1`
document into `map[string]map[string]json.RawMessage`; each value is then resolved by
`decodePersistedStringValue(rec, key)`:

- absent key (or zero-length raw value) → `""` (not pinned, consistent with `omitempty`);
- present JSON string → the decoded string, including `""` for an explicit empty string;
- any other present token — explicit `null`, number, boolean, object, array — → error, so
  `decodePersistedString` fails the test instead of coercing malformed state to `""`.

`TestDecodePersistedStringStrict` executes every branch of that table, so the assertion surface
cannot silently loosen again. Both cascade tests assert through `persistedNodeBasePair`; they never
read the public `GetRunState` projection, which does not expose `based_source`.
