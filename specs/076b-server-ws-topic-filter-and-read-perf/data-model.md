# Data Model: 076b

## 1. `sessionRuntimeCacheEntry` (`internal/server/session_runtime.go`)

```go
type sessionRuntimeCacheEntry struct {
    size     int64          // ObjectMeta.SizeBytes at read time
    sha256   string         // ObjectMeta.SHA256 at read time
    digest   *runtimeDigest // deep-cloned snapshot of the summary
}
```

Cache container on `Server`:

```go
// field added to Server in server.go
sessionRuntimeMu      sync.Mutex
sessionRuntimeEntries map[string]sessionRuntimeCacheEntry
sessionRuntimeOrder   []string // FIFO insertion order of cache keys
```

- **Key**: `runID + "\x00" + nodeAddr + "\x00" + strconv.FormatUint(epoch, 10)`.
- **Capacity**: `sessionRuntimeCacheCapacity = 512`.
- **Invariant**: the mutex is never held across `BlobStore.Stat`/`Get`; entries are only read/written
  in short critical sections, and the stored digest is never handed out by reference.
- **Eviction**: when an insert would exceed 512, drop `order[0]` and its map entry, then append.
  A repeated put for an existing key refreshes the value without duplicating the order slot.
- **Fingerprint match**: `entry.size == meta.SizeBytes && entry.sha256 == meta.SHA256` ⇒ return
  `entry.digest.clone()` without `Get`.
- **Invalidation**: a changed fingerprint is a miss; the entry is overwritten after the successful
  `Get` + summarize.

## 2. `runtimeDigest` clone

```go
func cloneRuntimeDigest(d *runtimeDigest) *runtimeDigest
func (d *runtimeDigest) clone() *runtimeDigest
```

- `roles` is a fresh map; each `*roleRuntimeDigest` is a fresh struct; each `usage` (`*harnessruntime.TokenUsage`)
  is a fresh struct copy. nil receivers and nil map entries are preserved.

## 3. `wsClient` topic subscription (`internal/server/ws_hub.go`)

```go
type wsClient struct {
    runID  string
    topics map[string]struct{} // nil/empty => all topics
    ch     chan []byte
    cancel context.CancelFunc
}
```

- `subscribe(runID string, topics map[string]struct{}, cancel context.CancelFunc)`.
- Non-empty `topics` and `ev.Topic` not present ⇒ the client is skipped entirely.
- Buffer size: `defaultWSClientBuffer = 512`.

## 4. Event classification for overflow

| Condition | On full channel |
|---|---|
| `ev.Topic == daemon.EventsTopic` **and** (`strings.HasSuffix(ev.Type, "_delta")` or `ev.Type == "tool_shell_output"`) | drop the frame, keep the client (`cancel` not called) |
| anything else | collect as slow → `cancel()` outside the lock |

## 5. Static asset metadata (`internal/webui/handler.go`)

```go
type staticHandler struct {
    distFS    fs.FS
    index     []byte
    indexETag string          // `"sha256-<hex>"`
    gzipCache sync.Map        // map[string]*gzipEntry (clean path -> bytes)
}
```

- `Cache-Control: public, max-age=31536000, immutable` for `/assets/*`.
- `Cache-Control: no-cache` for the SPA entry and route fallbacks.
- `ETag` variants: identity `"sha256-<hex>"`, gzip `"sha256-<hex>-gzip"`.
- `Vary: Accept-Encoding` on every text representation.
