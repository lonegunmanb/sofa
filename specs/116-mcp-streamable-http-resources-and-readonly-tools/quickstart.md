# Quickstart: exercising slice 116

## 1. Run the slice tests

```bash
go test ./internal/mcpserver/ -run 'TestMCPServer_AuthAllMethodOriginAndSPAIsolation|TestMCPResources_ZipArtifactDirectoryHTMLAndSizeGuard|TestMCPReadTools_LogTailCapSensitiveMaskAndDecisionDeeplink' -count=1 -v
```

## 2. Full quality gate

```bash
go run ./scripts/check-go-quality.go
```

The script runs `gofmt -l`, `go vet ./...` and `go test ./... -count=1`.

## 3. Manual smoke test against a dev control plane

```bash
sofa server --dev --public-addr 127.0.0.1:8080
```

`/mcp` is tokenless in this mode but still `Origin`-gated. Initialize a session:

```bash
curl -sS -D- -X POST http://127.0.0.1:8080/mcp \
  -H 'Content-Type: application/json' \
  -H 'Accept: application/json, text/event-stream' \
  -d '{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"curl","version":"1"}}}'
```

The response carries `Mcp-Session-Id`; subsequent calls must repeat it. A cross-site `Origin` is
rejected:

```bash
curl -sS -o /dev/null -w '%{http_code}\n' -X POST http://127.0.0.1:8080/mcp \
  -H 'Origin: https://evil.example' \
  -H 'Content-Type: application/json' \
  -d '{}'   # => 403
```

With a token configured (non-dev), a bare request is rejected:

```bash
sofa server --public-addr 127.0.0.1:8080 --api-token s3cret
curl -sS -o /dev/null -w '%{http_code}\n' -X POST http://127.0.0.1:8080/mcp -d '{}'   # => 401
```

## 4. Reading resources from an MCP host

Paste the endpoint into any MCP-capable host:

```json
{
  "mcpServers": {
    "sofa": {
      "type": "http",
      "url": "http://127.0.0.1:8080/mcp",
      "headers": { "Authorization": "Bearer s3cret" }
    }
  }
}
```

Available resources:

- `sofa://runs/{run_id}/topology`
- `sofa://runs/{run_id}/nodes/{node_addr}/timeline`
- `sofa://runs/{run_id}/artifacts/{artifact_id}`
- `sofa://workers/capacity`

## 5. Expected security behaviour

| Request | Result |
| :--- | :--- |
| `POST /mcp` with a valid token, no `Origin` | normal JSON-RPC |
| `POST /mcp` with `Origin: null` | `403 {"error":"forbidden: null origin is not permitted"}` |
| `POST /mcp` with a cross-site `Origin` | `403 {"error":"forbidden: origin host ... does not match ..."}` |
| `GET /mcp/unknown` with `UIHandler` configured | `404 {"error":"not found"}` (never SPA HTML) |
| `sofa_get_run` on a run with a sensitive output | `"value": "<sensitive>"` |
| `sofa_list_vars` on a sensitive variable | `"value": null` |
| `sofa_get_decision_brief` | text + `/decisions/…` deeplink, never `widget_html` |
