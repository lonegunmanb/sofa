# Quickstart — 075d

## Prerequisites

- A sofa server with `--allow-host-sandbox` **not** set (so the host-sandbox guard is active) and a
  bearer token exported as `SOFA_TOKEN`.
- One run (`run-1`) where `worker.plan` succeeded and `worker.impl` failed after a commit.

## 1. Inspect a node's HCL

```console
$ curl -s -H "Authorization: Bearer $SOFA_TOKEN" \
    "$SOFA/api/v1/runs/run-1/nodes/worker.impl/hcl" | jq .
{
  "run_id": "run-1",
  "node_addr": "worker.impl",
  "kind": "worker",
  "hcl": "worker \"impl\" {\n  sandbox      = sandbox.go_env\n  harness      = harness.copilot\n  model_provider = model_provider.copilot_default\n  model        = \"gpt-4.1\"\n  prompt       = \"implement\"\n}\n",
  "has_work_head": true,
  "work_head_sha": "2222...",
  "base_sha": "1111...",
  "available_symbols": {"sandboxes":["go_env"],"harnesses":["copilot"],"...":"..."}
}
```

Call it twice and watch the server log: the second call does **no** archive download
(`planArchiveCache` hit keyed by `PlanSHA256`).

Same thing from the CLI, editable round-trip:

```console
$ sofa diverge run-1 worker.impl --print-hcl > impl.sofa.hcl
$ $EDITOR impl.sofa.hcl          # change model / prompt
```

## 2. Diverge from the committed head

```console
$ sofa diverge run-1 worker.impl -f impl.sofa.hcl --from-head
run-2 (namespace=default status=PENDING)
```

Equivalent REST call:

```console
$ curl -s -X POST -H "Authorization: Bearer $SOFA_TOKEN" -H 'Content-Type: application/json' \
    "$SOFA/api/v1/runs/run-1/nodes/worker.impl/diverge" \
    -d '{"base_mode":"work_head","override_mode":"merge",
         "inline_hcl":"model = \"gpt-5\"","envs":{"LOG_LEVEL":"debug"}}' | jq .
{"run_id":"run-2","parent_run_id":"run-1","diverged_from_node":"worker.impl",
 "base_mode":"work_head","namespace":"default","status":"PENDING"}
```

What happened:

- `worker.plan` (and any other already-succeeded node outside the reset subgraph) is **seeded**, not
  re-executed; its artifacts and logs were copied under `runs/run-2/...`.
- `sofa/base/run-2/worker.plan` … `sofa/work/run-2/worker.plan` were pushed in a **single**
  `git push` to the repository.
- `worker.impl` restarts from `BaseSHA = work_head_sha` with the merged model/prompt.
- The source run's transient secrets were **not** copied; only `LOG_LEVEL` from this request was.

## 3. Verify isolation

```console
$ curl -s -X DELETE -H "Authorization: Bearer $SOFA_TOKEN" "$SOFA/api/v1/runs/run-1"
$ curl -s -H "Authorization: Bearer $SOFA_TOKEN" \
    "$SOFA/api/v1/runs/run-2/nodes/worker.plan/logs" | head -1   # still available
```

## 4. Guards you will hit

```console
$ sofa diverge run-1 worker.impl --hcl 'upstream = []'
error: invalid override for worker.impl
  1:1 worker.impl: Unsupported argument (upstream is owned by the planner)
```

```console
$ sofa diverge run-1 worker.impl --hcl 'sandbox = sandbox.host_env'
error: sandbox.host_env requires --allow-host-sandbox on the server     # HTTP 403
```

```console
$ sofa diverge run-1 worker.impl --hcl 'prompt = "x"'   # when worker.plan is FAILED
error: upstream node worker.plan is FAILED                              # HTTP 409
```
