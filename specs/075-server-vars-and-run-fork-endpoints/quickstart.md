# Quickstart: server vars and run fork

**Feature**: `075-server-vars-and-run-fork-endpoints`

## Prerequisites

```bash
sofa server --dev --port 8080
export SOFA_TOKEN=<APIToken if configured>
export BASE=http://127.0.0.1:8080/api/v1
```

## 1. List namespace variables

```bash
curl -sS -H "Authorization: Bearer $SOFA_TOKEN" \
  "$BASE/vars?scope=namespace&namespace=default"
```

```json
{ "scope": "namespace", "namespace": "default", "run_id": "",
  "vars": [ { "name": "api_key", "sensitive": true, "value": null } ] }
```

## 2. Upsert namespace variables

```bash
curl -sS -X PUT -H "Authorization: Bearer $SOFA_TOKEN" \
  -H 'Content-Type: application/json' \
  -d '{"scope":"namespace","namespace":"default","entries":[
        {"name":"parallelism","value":"4","sensitive":false},
        {"name":"api_key","value":"\"s3cr3t\"","sensitive":true}]}' \
  "$BASE/vars"
```

```json
{ "updated": ["api_key", "parallelism"] }
```

## 3. Delete a variable

```bash
curl -sS -X DELETE -H "Authorization: Bearer $SOFA_TOKEN" \
  "$BASE/vars/parallelism?scope=namespace&namespace=default"
```

```json
{ "deleted": true }
```

## 4. Inspect the variables of a run plan

```bash
curl -sS -H "Authorization: Bearer $SOFA_TOKEN" \
  "$BASE/runs/run-3f2a/vars"
```

```json
{
  "run_id": "run-3f2a",
  "namespace": "default",
  "plan_sha256": "9d1c…",
  "vars": [
    { "name": "parallelism", "kind": "number", "type_expr": "number",
      "description": "worker fan-out", "sensitive": false, "nullable": false,
      "has_default": true, "is_custom": false, "is_set": true,
      "source_scope": "plan_snapshot", "value": 2 },
    { "name": "api_key", "kind": "string", "type_expr": "string",
      "description": "", "sensitive": true, "nullable": false,
      "has_default": false, "is_custom": false, "is_set": true,
      "source_scope": "namespace", "value": null }
  ]
}
```

`api_key` never exposes a value, prefix, length, mask or default.

## 5. Fork the run with overrides

```bash
curl -sS -X POST -H "Authorization: Bearer $SOFA_TOKEN" \
  -H 'Content-Type: application/json' \
  -d '{"namespace":"default","persist_scope":"namespace",
       "vars":{"parallelism":4,"enable_opt":true},
       "new_custom":[{"name":"extra_flag","value":"\"on\"","sensitive":false}]}' \
  "$BASE/runs/run-3f2a/fork"
```

```json
{ "run_id": "run-8b17", "namespace": "default", "status": "pending",
  "plan_sha256": "4a77…" }
```

The new run is compiled from the fork's immutable archive with the fork's merged variable set: the
original `plan_snapshot` values are preserved unless overridden, no run-scoped secret from
`run-3f2a` is inherited, the new run gets its own `runs/run-8b17/plan/plan.sofaplan` blob, and
preflight is evaluated against `namespace=default` / `run-8b17`.

### Failure modes to expect

| Case | Status |
|------|--------|
| `parallelism` fails a `validation` block | 422 with the diagnostic |
| `sandbox "host"` outside `--dev` | 422 `sandbox runtime "host" is only allowed in single-node "sofa server --dev" mode` |
| preflight missing env var in the new scope | 422 |
| unknown source run | 404 |
| `persist_scope` conflicting sensitive kind | 409 |

## 6. Sensitive plan variables never reach the transcript

Any HCL `variable` marked `sensitive = true` is collected by the run actor from
`Plan.Context()["var"]`, forwarded through `DispatchSpec.SensitiveVarValues` into
`daemon.StartNodeRequest.SecretValues`, and appended to the `redact.New` value list. Log lines and
the persisted `.jsonl` metadata show `[redacted]`, and the value is never added to `ResolvedEnv`.
