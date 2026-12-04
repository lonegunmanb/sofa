# Quickstart: 060d

```bash
# Fast Go unit suite (Tier 1)
go test ./internal/server/... ./internal/cli/... -count=1

# Full gates
gofmt -l .
go vet ./...
go test ./... -count=1

# Frontend
npm --prefix web run typecheck
npm --prefix web test -- --run

# Rebuild embedded dashboard assets
go run ./scripts/build-webui.go
```

Manual smoke test against a local server:

```bash
# Board conversation (empty until the node posts or a human writes)
curl -s -H "Authorization: Bearer <token>" \
  http://127.0.0.1:8080/api/v1/runs/<run>/nodes/<node>/messages

# Human board message (alias: /diary-messages)
curl -s -X POST -H "Authorization: Bearer <token>" -H 'Content-Type: application/json' \
  -d '{"message":"请汇报进度"}' \
  http://127.0.0.1:8080/api/v1/runs/<run>/nodes/<node>/messages

# Cross-epoch logs, newest 2 lines
curl -si -H "Authorization: Bearer <token>" \
  'http://127.0.0.1:8080/api/v1/runs/<run>/nodes/<node>/logs?tail_lines=2'
# expect 200, X-Sofa-Logs-Truncated: true, application/x-ndjson

# Clear conversation on rerun
sofa rerun <run> <node> --reason "重来" --clear-chat
# Aliases
sofa comment <run> <node> -m "请汇报进度"
sofa msg <run> <node> -m "请汇报进度"
```
