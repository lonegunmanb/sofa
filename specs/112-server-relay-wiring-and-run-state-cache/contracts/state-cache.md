# Contract: `CachingBackend` Run-State Cache

## Construction

```go
func NewCachingBackend(inner Backend, opts StateCacheOptions) *CachingBackend
```

- A nil `inner` is permitted at construction time but every method then returns
  `errors.New("server: caching backend has no inner backend")` rather than panicking.
- Options are normalised once: `ActiveTTL=2s`, `TerminalTTL=30s`, `MaxEntries=512`, `Clock=UTC now`.

## Cached Method

Only `GetRunState(ctx, runID)` is cached. The other 20 `Backend` methods delegate directly and keep
their exact signature and error translation.

### Invalidation triggers

| Trigger | Mechanism |
|---------|-----------|
| Run-event PubSub delivery | `Server.HandlePubSubEvent` detects `run.DefaultRunEventsTopic`, decodes `{run_id}`, calls `invalidateRunCache(runID)` **before** WS fan-out. |
| Daemon tool-log PubSub | `daemon.EventsTopic` never invalidates. |
| Writes | `defer c.InvalidateRun(runID)` around `PauseRun`, `ResumeRun`, `DeleteRun`, `RerunNode`, `EnqueueInterjection`, `SubmitDecision`, `DeleteRunScope`. |
| `StartRun` | Invalidate `req.RunID` and, when present, `resp.RunID` after the call. |
| Read miss on a known target | `handleGetNode`, `handlePostBoardMessage`, `findArtifactInRun` invalidate and refetch exactly once. |
| TTL | Active 2 s, terminal (`SUCCEEDED|FAILED|DELETED`) 30 s. |
| Bound | At most `MaxEntries`; insertion evicts the entry with the earliest `expiresAt`. |

Invalidation under `mu`: `gens[runID]++`, `delete(entries, runID)`; outside `mu`: `sf.Forget(runID)`.

### Generation guard

1. Fetch closure captures `fetchGen := gens[runID]` under `mu` before calling the inner backend.
2. Result is stored only if `gens[runID] == fetchGen` at store time.
3. A write or PubSub invalidation between capture and store therefore discards the stale snapshot;
   the next read performs a fresh fetch and cannot observe a 30 s stale terminal projection.

### Singleflight cancellation isolation

- The shared fetch runs with
  `context.WithTimeout(context.WithoutCancel(ctx), protocol.DefaultStepRPCTimeout)`.
- Cancelling the caller that happened to start the flight returns `ctx.Err()` to that caller only.
- Every other waiter still receives the shared successful result; the inner backend is called once.
- Each caller receives its own deep clone.

### Clone guarantees

- The stored value and every returned value are produced by a JSON marshal/unmarshal round trip into
  a fresh `*run.GetRunStateResp` (all involved fields are JSON-tagged).
- Mutating a returned value can never alter cached state or another caller's value.
- A clone failure is returned to the caller and the affected entry is dropped.

### Errors

- Inner errors are never cached.
- Nil responses are never cached.
- Empty or whitespace-only `runID` is passed through to the inner backend without caching.

## Contract Tests

| Test | Guarantee |
|------|-----------|
| `TestCachingBackend_GenerationGuardPreventsStaleTerminalPopulateAfterInvalidate` | No stale terminal backfill |
| `TestCachingBackend_SingleflightIsolatesCallerCancellation` | Cancellation isolation |
| `TestCachingBackend_SingleflightCoalescesConcurrentMisses` | One inner call, independent clones |
| `TestCachingBackend_WriteMethodsInvalidateRun` | All 8 write methods invalidate |
| `TestCachingBackend_TTLAwareEvictionAndCloneIsolation` | TTLs, eviction order, clone isolation |
