# Contract — `CachingBackend` State Cache

Package: `internal/server` — file `state_cache.go`.

## Public surface

```go
type StateCacheOptions struct {
    ActiveTTL   time.Duration
    TerminalTTL time.Duration
    MaxEntries  int
    Clock       func() time.Time
}

type RunCacheInvalidator interface { InvalidateRun(runID string) }

func NewCachingBackend(inner Backend, opts StateCacheOptions) *CachingBackend
func (c *CachingBackend) InvalidateRun(runID string)

var _ Backend            = (*CachingBackend)(nil)
var _ RunCacheInvalidator = (*CachingBackend)(nil)
```

Defaults: `ActiveTTL = 2 * time.Second`, `TerminalTTL = 30 * time.Second`, `MaxEntries = 512`,
`Clock = time.Now`.

## Cached method

Only `GetRunState` is cached. The other 20 methods delegate directly to `inner`; the eight write
methods additionally invalidate.

## Invalidation triggers

| Trigger | Scope | Timing |
| --- | --- | --- |
| `InvalidateRun(runID)` direct call | one run | immediate |
| `StartRun` | `req.RunID` and `resp.RunID` when non-empty | `defer` — fires even on transport error |
| `PauseRun` | `req.RunID` | `defer` |
| `ResumeRun` | `req.RunID` | `defer` |
| `DeleteRun` | `req.RunID` | `defer` |
| `RerunNode` | `req.RunID` | `defer` |
| `EnqueueInterjection` | `req.RunID` | `defer` |
| `SubmitDecision` | `req.RunID` | `defer` |
| `DeleteRunScope` | `req.RunID` | `defer` |
| `Server.HandlePubSubEvent` | payload `run_id` on `run.DefaultRunEventsTopic` | before WS fan-out |
| `getRunStateWithRetryOnMiss` | requested `runID` | before the single retry |

`daemon.EventsTopic` (`sofa-events`) MUST NOT invalidate.

An invalidation is:

```
mu.Lock()
gens[runID]++
delete(entries, runID)
mu.Unlock()
sf.Forget(runID)
```

## TTL and eviction rules

- TTL is computed at insert time from the response `Status`:
  `SUCCEEDED|FAILED|DELETED` → `TerminalTTL`, otherwise `ActiveTTL`.
- A hit requires `now.Before(expiresAt)`; an expired entry is deleted and treated as a miss.
- Before inserting a **new** key while `len(entries) >= MaxEntries`, the entry with the earliest
  `expiresAt` is evicted. Existing keys are overwritten without eviction.
- Insertion stores a deep clone owned by the cache; the caller's copy is independent.

## Generation guard

1. On a miss, inside the singleflight closure: lock, read `fetchGen := gens[runID]`, unlock.
2. Fetch from `inner`.
3. On success with non-nil response: lock; store only if `gens[runID] == fetchGen`; unlock.
   Otherwise drop the result entirely (no TTL, no eviction side effect).

This is the sole defence against a slow fetch resurrecting terminal state after a write
invalidated it. It is required for both correctness and SC-005.

## Singleflight and cancellation isolation

- Misses use `c.sf.DoChan(runID, fn)`; `fn` runs under
  `context.WithTimeout(context.WithoutCancel(ctx), protocol.DefaultStepRPCTimeout)` and cancels its
  own context via `defer cancel()`.
- `context.WithoutCancel` detaches the shared fetch from *any single* caller's cancellation, so a
  cancelled dashboard tab cannot abort the shared fetch for the other callers.
- The outer `select` races `<-ch` against `<-ctx.Done()`; a cancelled caller returns its context
  error while the shared fetch keeps running and still populates the cache.
- Errors are not cached; `sf.Forget` runs on explicit invalidation only.

## Clone guarantees

- Cache hits return a deep clone; the cached pointer is never exposed.
- Cache inserts store a deep clone of the backend response.
- The singleflight result is cloned before being returned to each caller.
- Cloning uses a JSON round-trip into a fresh `*run.GetRunStateResp` (all fields are JSON-tagged,
  so the copy is exhaustive and automatically extends to new fields).
- A clone failure returns the error and drops the entry, so no caller observes shared mutation.

## Error and nil rules

- A backend error is returned unchanged and never cached.
- A nil response with a nil error is returned as `nil, nil` and never cached.
- A trimmed-empty `runID` bypasses the cache (`inner.GetRunState` directly) and never touches
  `entries`, `gens`, or `sf`.

## Concurrency invariants

- The mutex is never held during IO, JSON cloning, or singleflight execution.
- `entries` and `gens` are read/written only under `mu`.
- Cloning happens outside the lock on the copied pointer, which is immutable by construction.
