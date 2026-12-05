# Contract: Node Worker Configuration API

## Endpoint

`GET /api/v1/runs/{run_id}/nodes/{node_addr}`

Existing response fields are unchanged. One optional field is added:

```json
{
  "run_id": "run-1",
  "node_addr": "worker.a",
  "status": "PENDING",
  "worker_session": { "configured": true, "model": "gpt-4o", "...": "..." },
  "qc_session":     { "configured": true, "model": "gpt-4o", "...": "..." },
  "worker_config": {
    "source": "plan",
    "model": "gpt-4o",
    "harness": { "address": "harness.copilot", "name": "copilot", "version": "v1.2.0" },
    "sandbox": { "address": "sandbox.podman", "runtime": "podman", "image": "ubuntu:24.04" },
    "model_provider": {
      "address": "model_provider.openai",
      "type": "openai",
      "endpoint": "https://api.example/v1",
      "api_key_ref": "secret.openai",
      "has_inline_api_key": false,
      "header_keys": ["X-Tenant"]
    },
    "qc": { "max_qc_rounds": 2, "criteria": { "correctness": "tests pass" } },
    "fallbacks": [ { "name": "retry", "on": ["qc_failed"], "target": "worker.b" } ]
  }
}
```

## `worker_config` shape

`WorkerConfigSummary` (snake_case, `omitempty` except `source`):

- `source`: `"dispatch"` | `"plan"`.
- Scalars: `model`, `profile`, `reasoning_effort`, `upstream_ref`, `upstream_expr`, `base_sha`,
  `required_arch`, `permission`, `timeout`, `checkpoint_interval`, `terminate_tool_id`,
  `system_prompt`, `prompt`.
- Integers: `checkpoint_rounds`, `checkpoint_tool_calls`, `max_protocol_attempts`.
- Lists: `writable_paths`, `tool_ids`, `mcp_tool_ids`, `mcp_resource_ids`, `allowed_tools`,
  `disallowed_tools`, `skill_directories`, `skills`, `disabled_skills`.
- Maps: `tool_call_quota`.
- Objects: `harness`, `sandbox`, `model_provider`, `retry`, `qc`, `artifacts[]`, `imports[]`,
  `fallbacks[]`.
- Flags: `system_prompt_masked`, `system_prompt_deferred`, `prompt_masked`, `prompt_deferred`,
  `qc.criteria_masked`, `qc.criteria_deferred`.

Nested shapes are defined field-by-field in `data-model.md`.

## Guarantees

### G1 — Zero secret material

The response body never contains:

- `provider.APIKey` or `provider.BearerToken` plaintext (only `has_inline_*: true`),
- `provider.Headers` **values** (only `header_keys`),
- cty values marked `golden.SensitiveMark` / `marks.Sensitive` (rendered `"[REDACTED]"`),
- sensitive input-variable plaintext (scrubbed by `redact.Redactor`),
- prompt/criteria suffixes (masked values are fully replaced, never truncated).

`sanitizeCtyToAny` also redacts any object key matching
`(?i)(token|secret|password|api_?key|authorization|private_?key)`.

### G2 — Source precedence

1. If `NodeActor.GetState` has a `DispatchSpec`, `source == "dispatch"` and the DTO is the
   authoritative effective config.
2. Otherwise, for `kind == "worker"` or `parent_dynamic_addr != ""`, the control plane attempts
   the compiled plan and returns `source == "plan"`.
3. Otherwise `worker_config` is omitted.

### G3 — `projection=board` isolation

With `?projection=board`:

- `loadPlanArchive` is **never** called,
- `BlobStore.Get` call count must not increase,
- only actor-owned data is returned.

### G4 — Best-effort degradation

`BlobStore == nil`, empty `PlanBlobKey`, archive load failure, node not found in the plan, an
undecodable fragment or an evaluation failure must **not** turn the endpoint into `5xx`. The
endpoint returns `200` with `worker_config` omitted (sessions still actor-owned or omitted).

### G5 — Session backfill

When the static path resolves a worker fragment and the actor has no session:

- `worker_session` and `qc_session` are synthesized with `configured: true` and no `runtime`,
- `qc_session` is only emitted when the worker declares a `qc` block,
- actor-owned sessions always win (never overwritten).

### G6 — Determinism

`artifacts[]` and `imports[]` are sorted by `name`; `header_keys[]` is lexicographically sorted.
Repeated calls with identical state produce byte-identical JSON.

## Error responses

Unchanged from today: `404` when the run/node is unknown, `5xx` only for backend failures
unrelated to this projection. The projection itself contributes no new error codes.
