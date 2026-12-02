# 050c — Quickstart

## Targeted test

```bash
go test ./internal/server/ -run 'TestServer_NodeDetail' -count=1 -v
```

## Full Tier 1 gate

```bash
gofmt -l .
go vet ./...
go test ./... -count=1
```

## Manual shape check

```bash
curl -s -H "Authorization: Bearer $SOFA_API_TOKEN" \
  "http://127.0.0.1:8080/api/v1/runs/run-050c/nodes/worker.build" | jq '.after_steps'
```

Expected for a host with a two-step chain:

```json
[
  {"index":0,"address":"action.github_pr.upsert_pr","kind":"action","status":"SUCCEEDED",
   "updated_url":"https://github.com/o/r/pull/7","updated_branch":"sofa/run/worker-build",
   "updated_sha":"abc123"},
  {"index":1,"address":"action.tool.notify","kind":"action","status":"FAILED","error_message":"boom"}
]
```

A chainless `worker` or `merge` host returns `null` from `jq '.after_steps'` because the key is
absent.

Sensitive step output defaults to:

```json
{"index":0,"status":"SUCCEEDED","output":"<sensitive>","output_masked":true}
```

Operator opt-in:

```bash
curl -s -H "Authorization: Bearer $SOFA_API_TOKEN" \
  "http://127.0.0.1:8080/api/v1/runs/run-050c/nodes/worker.build?reveal_sensitive=true"
```
