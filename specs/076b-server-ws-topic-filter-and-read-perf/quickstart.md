# Quickstart: 076b

## Verify the slice

```bash
gofmt -l .
go vet ./...
go test ./internal/server/... ./internal/webui/... -count=1
go test ./internal/server/... ./internal/webui/... -count=1 -race
go test ./... -count=1
```

## Manual spot checks (optional)

With a local server already running (do **not** start a long-lived server just for this slice):

```bash
# Badge count: exactly one key, no card bodies
curl -s -H "Authorization: Bearer $TOKEN" \
  'http://127.0.0.1:8080/api/v1/decisions?status=PENDING&count_only=true'
# -> {"count":0}

# Node detail is self-contained
curl -s -H "Authorization: Bearer $TOKEN" \
  'http://127.0.0.1:8080/api/v1/runs/<run>/nodes/merge.main' | jq '.decision_cards'

# Sensitive after-step output stays masked
curl -s -H "Authorization: Bearer $TOKEN" \
  'http://127.0.0.1:8080/api/v1/runs/<run>' | grep -c '<sensitive>'

# WebSocket topic filter
websocat -H='Sec-WebSocket-Protocol: sofa.v1,sofa.bearer.'"$B64" \
  'ws://127.0.0.1:8080/api/v1/ws?topics=sofa.run.events'

# Asset caching
curl -sI -H 'Accept-Encoding: gzip' 'http://127.0.0.1:8080/assets/<hashed>.js'
curl -sI -H 'If-None-Match: "sha256-..."' 'http://127.0.0.1:8080/'
```

## Where to look

- Handler pruning/count: `internal/server/handlers.go` `handleListDecisions`.
- Digest cache: `internal/server/session_runtime.go`.
- Topic filter: `internal/server/ws_hub.go` `subscribe` / `Publish` / `handleWebSocket`.
- Asset caching: `internal/webui/handler.go`.
