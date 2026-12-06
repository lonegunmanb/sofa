# Quickstart: Slice 118

## Run the focused tests

```bash
go test ./internal/actor/mcpjournal/ ./internal/mcpserver/ -count=1
```

## Run the whole quality gate

```bash
go run ./scripts/check-go-quality.go
```

## Try the wire protocol by hand

```bash
# start a dev server (tokenless loopback only)
go run ./cmd/sofa server --dev &

# list event descriptors
curl -s http://127.0.0.1:8080/mcp \
  -H 'Content-Type: application/json' \
  -H 'Accept: application/json, text/event-stream' \
  -d '{"jsonrpc":"2.0","id":1,"method":"events/list"}'

# bootstrap a poll cursor
curl -s http://127.0.0.1:8080/mcp \
  -H 'Content-Type: application/json' \
  -H 'Accept: application/json, text/event-stream' \
  -d '{"jsonrpc":"2.0","id":2,"method":"events/poll","params":{"name":"sofa.control.event","cursor":null}}'

# follow the aggregate stream
curl -N http://127.0.0.1:8080/mcp \
  -H 'Content-Type: application/json' \
  -H 'Accept: application/json, text/event-stream' \
  -H 'Mcp-Name: sofa.control.event' \
  -d '{"jsonrpc":"2.0","id":7,"method":"events/stream","params":{"name":"sofa.control.event","cursor":null}}'
```

## What to observe

- `initialize` advertises `capabilities.extensions["io.modelcontextprotocol/events"]`.
- `events/list` returns seven descriptors, each with `delivery: ["poll","push"]`.
- A null cursor yields an empty page and a `v1:<epoch>:<seq>` tail cursor.
- The stream sends `notifications/events/active` first, then live events with
  `_meta["io.modelcontextprotocol/subscriptionId"]`, and heartbeats every 30s.
- `Ctrl-C` on the server (`StopPublic`) closes the SSE stream in under 100ms with a final
  `StreamEventsResult`.
