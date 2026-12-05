# Quickstart — Slice 112 Verification

All commands run from `/workspace`.

## 0. Format and vet

```bash
gofmt -l .          # must print nothing
go vet ./...        # must be silent
go build ./...
```

## 1. Tier 1 — unit tests for the cache and server contracts

```bash
go test ./... -count=1
```

Focused:

```bash
go test ./internal/server/ -run 'TestCachingBackend' -count=1 -v
go test ./internal/server/ -run 'TestServer_RunEventPubSub' -count=1 -v
go test ./internal/server/ -run 'TestServer_GetNodeAndArtifactRetry' -count=1 -v
go test ./internal/server/ -run 'TestServer_StopPublic' -count=1 -v
go test ./internal/server/ -run 'TestServer_PublicPubSub' -count=1 -v
```

Race detector (required gate):

```bash
go test -race ./internal/server/ \
  -run 'TestCachingBackend|TestServer_RunEventPubSub|TestServer_GetNodeAndArtifactRetry|TestServer_StopPublic|TestServer_PublicPubSub' \
  -count=1
```

## 2. Tier 2 — real Dapr integration

Requires `daprd` (and `scheduler` for the scheduler-backed mode) on `PATH` or in `~/.dapr/bin`:

```bash
which daprd || ls ~/.dapr/bin/daprd
```

This workspace host sets `safe.bareRepository = explicit`, so the test's bare fixture repository
must be accessed with the override inherited by every `git` child process:

```bash
export GIT_CONFIG_COUNT=1
export GIT_CONFIG_KEY_0=safe.bareRepository
export GIT_CONFIG_VALUE_0=all
```

Then:

```bash
go test -tags integration ./internal/server/ \
  -run TestDaprServer_AsyncActorBusStreamingMergeZeroDeadlockAndFastReads \
  -count=1 -timeout 10m -v
```

Both real-Dapr tests together (one process, singleton-safe):

```bash
go test -tags integration ./internal/server/ -count=1 -timeout 15m
```

What it asserts:

- a `dynamic_worker` (2 workers) → `merge` run reaches `SUCCEEDED` with the real
  `RelayBus` (outbox + wake) wired;
- concurrent `GET /api/v1/runs/{id}` reads each complete in `< 200ms`;
- the median of ≥20 cache-hit reads is `< 5ms`;
- the inner `GetRunState` counter plateaus (proves hits, not just speed);
- `taskDispatcher.Shutdown` / `probeDispatcher.Shutdown` join within budget;
- `relayBus.Shutdown()` then `srv.StopPublic` is idempotent, `srv.Stop` is clean;
- no relay settle/classification errors during the quiet period.

## 3. Manual smoke (dev mode)

```bash
go run ./cmd/sofa server --dev --port 8080
```

While a run is active:

```bash
curl -s -o /dev/null -w '%{http_code}\n' localhost:8080/pubsub/sofa-actor-bus   # 404
curl -s localhost:8080/api/v1/runs | head
```

Then press `Ctrl-C` and confirm the 5 stages log in order with no `panic` or double-close error.

## 4. Cleanliness

The host owns Git. Do not run `git add/commit/push/checkout/reset/clean`. Expect a clean working
tree after the host captures the slice.
