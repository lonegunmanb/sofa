# Quickstart: Slice 117

## 1. Run the MCP write surface locally

```bash
go run ./cmd/sofa server --dev &
```

`--dev` enables tokenless loopback and the opt-in fuses default to disabled.

## 2. Mint an upload ticket

```jsonc
// tools/call
{ "name": "sofa_mint_plan_upload", "arguments": { "namespace": "team-a" } }
// result
{ "upload_url": "http://127.0.0.1:8080/api/v1/runs/upload-tickets/<ticket>",
  "run_id": "run-<uuid>", "expires_at": "2026-12-10T12:05:00Z" }
```

```bash
curl -X POST --data-binary @plan.sofaplan \
  "http://127.0.0.1:8080/api/v1/runs/upload-tickets/<ticket>"
```

## 3. Answer a decision card

```jsonc
{ "name": "sofa_respond_decision",
  "arguments": { "run_id": "run-...", "card_id": "card-...",
                 "answers": { "db": { "selected_options": ["postgres"] } } } }
```

`node_addr` may be omitted: the server resolves the owning node from the card, including a
`RunActor`-owned merge trap.

## 4. Observe the sensitive fence

```jsonc
{ "name": "sofa_upsert_vars",
  "arguments": { "scope": "namespace", "namespace": "team-a",
                 "entries": [ { "name": "db_pass", "value": "plain", "sensitive": false } ] } }
```

When `db_pass` is already `sensitive = true` at the `global` tier the client receives:

```
jsonrpc error -32024 Forbidden
data: {"scope":"namespace","name":"db_pass"}
```

## 5. Observe the lineage fuse

```bash
go run ./cmd/sofa server --dev --mcp-max-lineage-depth 2
```

Fork/diverge once → depth 1, again → depth 2, a third call fails with `-32025` and
`data.limit == "mcp_lineage_depth"`. A human `POST /api/v1/runs/{id}/fork` still succeeds with
`MCPLineageDepth == 0`.

## 6. Verify

```bash
gofmt -l internal cmd
go vet ./...
go test ./internal/mcpserver/... ./internal/server/... -count=1
go test ./... -count=1
go run ./scripts/check-go-quality.go
```
