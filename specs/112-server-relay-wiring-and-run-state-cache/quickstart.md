# Quickstart: 112 Server Relay Wiring and Run State Cache

All commands run from the repository root (`/workspace`).

## 1. Unit tests (Tier 1)

```bash
go test ./internal/server/ -run 'TestCachingBackend|TestServer_RunEventPubSub|TestServer_GetNodeAndArtifactRetry|TestServer_StopPublic|TestServer_PublicPubSub' -count=1
```

Race detector:

```bash
go test -race ./internal/server/ -run 'TestCachingBackend|TestServer_RunEventPubSub|TestServer_GetNodeAndArtifactRetry|TestServer_StopPublic|TestServer_PublicPubSub' -count=1
```

## 2. Real-Dapr integration test (Tier 2)

Requires `daprd` on `PATH` (the harness starts it). Allow up to ten minutes:

```bash
go test -tags integration ./internal/server/ -run TestDaprServer_AsyncActorBusStreamingMergeZeroDeadlockAndFastReads -count=1 -timeout 10m
```

The test starts a co-located WorkerDaemon and a control plane with a real relay bus, task dispatcher
and probe dispatcher, then polls `GET /api/v1/runs/{id}` concurrently while a `dynamic_worker` ×2
feeds a `merge`. It asserts every response is under 200 ms, cached reads are under 5 ms median, the
run reaches `SUCCEEDED`, and shutdown is clean.

## 3. Full local quality gate

```bash
gofmt -l .                                  # expected: no output
go vet ./...
go build ./...
go test ./... -count=1
```

The project gate is equivalent:

```bash
go run ./scripts/check-go-quality.go
```

## 4. Manual smoke test

```bash
go run ./cmd/sofa server --dev --listen 127.0.0.1:18080
```

While a run is active:

```bash
curl -s -o /dev/null -w '%{time_total}\n' \
  -H "Authorization: Bearer $SOFA_API_TOKEN" \
  http://127.0.0.1:18080/api/v1/runs/<run-id>
```

The first call may pay one RunActor RPC; subsequent calls inside the TTL must be sub-5 ms. Public
relay routes must 404:

```bash
curl -s -o /dev/null -w '%{http_code}\n' http://127.0.0.1:18080/pubsub/sofa-actor-bus   # 404
curl -s -o /dev/null -w '%{http_code}\n' http://127.0.0.1:18080/pubsub/sofa-actor-wake  # 404
```

Ctrl-C exercises the five-stage shutdown; the internal callback listener must outlive the public one.
