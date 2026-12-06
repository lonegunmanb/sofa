# Quickstart: `sofa mcp stdio` & `--local-authoring` (Slice 120)

## 1. Build & run the test suite

```bash
go build ./...
go test ./internal/cli/ -count=1 -run TestCLIMCPStdio -v
go run ./scripts/check-go-quality.go
```

## 2. Transparent bridge against a running control plane

```bash
# Terminal 1
sofa server --dev                                   # http://127.0.0.1:8080, /mcp mounted

# Terminal 2 — point a stdio MCP client at the bridge
sofa mcp stdio --server http://127.0.0.1:8080 --token "$SOFA_API_TOKEN"
```

The bridge reads newline-delimited JSON-RPC on stdin. Handshake by hand:

```bash
printf '%s\n' \
  '{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"claude-code","version":"1.0"}}}' \
  '{"jsonrpc":"2.0","method":"notifications/initialized"}' \
  '{"jsonrpc":"2.0","id":2,"method":"tools/list"}' \
| sofa mcp stdio --server http://127.0.0.1:8080 --token "$SOFA_API_TOKEN" | jq -c '{id, m: (.result.tools // [] | length)}'
```

Expected: `initialize` echoes the server's own `serverInfo`, and `tools/list` reports the remote tool
count with **no** `sofa_local_*` entry. Every stdout line is a complete JSON document.

A typical IDE configuration (`~/.config/claude/claude_desktop_config.json`-style):

```json
{
  "mcpServers": {
    "sofa": {
      "command": "sofa",
      "args": ["mcp", "stdio", "--server", "http://127.0.0.1:8080"],
      "env": { "SOFA_API_TOKEN": "…" }
    }
  }
}
```

Startup fails immediately if `/mcp` is unreachable — that is intended, so the IDE surfaces a broken
connection instead of an empty tool list.

## 3. Two concurrent event streams on one stdout

`events/stream` derives its subscription id from the JSON-RPC id, so give each stream its own id:

```bash
printf '%s\n' \
  '{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"claude-code","version":"1.0"}}}' \
  '{"jsonrpc":"2.0","method":"notifications/initialized"}' \
  '{"jsonrpc":"2.0","id":101,"method":"events/stream","params":{}}' \
  '{"jsonrpc":"2.0","id":102,"method":"events/stream","params":{}}' \
| sofa mcp stdio --server http://127.0.0.1:8080 --token "$SOFA_API_TOKEN" \
| jq -c 'select(.method=="notifications/events/active") | .params._meta["io.modelcontextprotocol/subscriptionId"]'
```

Each frame keeps its own subscription id; the bridge never rewrites `_meta`.

## 4. Offline local authoring

No server required for the first three tools:

```bash
mkdir -p /tmp/demo && cd /tmp/demo
cat > main.sofa.hcl <<'HCL'
source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}

sandbox "sb" {
  runtime = "podman"
  image   = "alpine:latest"
}

model_provider "openai" {
  type     = "openai"
  endpoint = "https://api.openai.com/v1"
  api_key  = "literal-token"
}

harness "scripted" {}

worker "build" {
  upstream      = source.project
  model         = "gpt-5-mini"
  system_prompt = "ship it"
}
HCL

cd /workspace
printf '%s\n' \
  '{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"claude-code","version":"1.0"}}}' \
  '{"jsonrpc":"2.0","method":"notifications/initialized"}' \
  '{"jsonrpc":"2.0","id":2,"method":"tools/list"}' \
  '{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"sofa_local_validate","arguments":{"dir":"/tmp/demo"}}}' \
  '{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"sofa_local_plan","arguments":{"dir":"/tmp/demo"}}}' \
| sofa mcp stdio --local-authoring --workspace-root /tmp/demo --server http://127.0.0.1:8080
```

`tools/list` returns exactly `sofa_local_init`, `sofa_local_validate`, `sofa_local_plan` — no
`sofa_local_apply`, because a ticket needs a live remote.

`sofa_local_validate` reports `node_count` and leaves `/tmp/demo/.sofa` **absent**.
`sofa_local_plan` writes `/tmp/demo/plan.sofaplan` and reports `plan_sha256`.

## 5. Apply through the ticket path

Bring the server up, then reuse the same session:

```bash
sofa server --dev &
sofa mcp stdio --local-authoring --workspace-root /tmp/demo --server http://127.0.0.1:8080 \
  --token "$SOFA_API_TOKEN" <<'JSONL'
{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"claude-code","version":"1.0"}}}
{"jsonrpc":"2.0","method":"notifications/initialized"}
{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"sofa_local_apply","arguments":{"target_path":"/tmp/demo","namespace":"default"}}}
JSONL
```

The result carries `run_id`, `namespace` and `status`. Confirm the provenance:

```bash
sofa run get <run_id> | jq '.created_by'    # {"kind":"mcp","client_name":"claude-code"}
```

`sofa_local_apply` only ever mints `sofa_mint_plan_upload` and streams the archive: no
`POST /api/v1/runs`, no multipart body.

## 6. Confirm the fence

```bash
ln -s /etc /tmp/demo/escape
printf '%s\n' \
  '{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{}}}' \
  '{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"sofa_local_plan","arguments":{"dir":"escape"}}}' \
| sofa mcp stdio --local-authoring --workspace-root /tmp/demo --server http://127.0.0.1:8080 \
| tail -1 | jq -c '.error.code'      # -32602
```

The same applies to `out_path: "../escaped.sofaplan"`; the refused file is never created.

## 7. Keep stdout clean

If an agent sees a parse error, pipe stderr separately and check it:

```bash
sofa mcp stdio --local-authoring … 2>/tmp/bridge.err | jq -c .
```

Everything a local compile has to say lands in `/tmp/bridge.err`; stdout only ever carries frames.
