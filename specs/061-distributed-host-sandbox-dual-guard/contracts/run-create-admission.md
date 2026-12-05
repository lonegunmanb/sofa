# Contract: `POST /api/v1/runs` Host-Sandbox Admission

**Surface**: `POST /api/v1/runs` (`internal/server/handlers.go` `handleCreateRun`)
**Policy input**: `server.Config.DevMode`, `server.Config.AllowHostSandbox` (new)

## Admission predicate

A request is a **host plan** when the uploaded `.sofaplan` root plan, or any nested module
plan, contains a node with `Kind == "sandbox"` and `workerspec.SandboxRuntimeIsHost(config)`
(the pre-existing recursive `planHasHostSandbox` helper, unchanged).

```
hostAllowed := cfg.DevMode || cfg.AllowHostSandbox
reject      := planHasHostSandbox(loaded.Plan) && !hostAllowed
```

## Rejection response

```
HTTP/1.1 422 Unprocessable Entity
Content-Type: application/json

{"error":"sandbox runtime \"host\" requires \"sofa server --dev\" or \"--allow-host-sandbox\""}
```

The message is **byte-exact** and asserted verbatim by tests. It is emitted *after* the
archive is validated and *before* `PreflightCheck`, so no backend state is touched
(`Backend.PreflightCheck` is never called for a rejected host plan).

## Accepted response

When `hostAllowed` is `true`, the handler proceeds with the unchanged create flow and
returns `201` with the standard body. No other field or status changes.

## Ordering relative to other failures

| # | Condition | Status | Body |
| --- | --- | --- | --- |
| 1 | backend/blobstore unavailable | 503 | `server backend or blob store unavailable` |
| 2 | invalid `run_id` | 400 | `invalid run_id …` |
| 3 | invalid env/secret key name | 400 | validation error |
| 4 | key in both `envs` and `secrets` | 409 | `key … cannot be specified in both …` |
| 5 | invalid archive | 400 | `invalid .sofaplan archive: …` |
| 6 | **host plan and host not allowed** | **422** | **exact message above** |
| 7 | preflight failure / missing keys | 422 (existing) | unchanged |
| 8 | success | 201 | unchanged |

Rows 1–5 and 7–8 are untouched; row 6 only widens from `!DevMode` to
`!DevMode && !AllowHostSandbox`.

## CLI mapping (`sofa server`)

| Input | Effective `cfg.AllowHostSandbox` |
| --- | --- |
| `--dev` | `true` (forced; `DevMode` is also `true`) |
| `--allow-host-sandbox` | `true` |
| `SOFA_ALLOW_HOST_SANDBOX=true` (no flag) | `true` |
| `SOFA_ALLOW_HOST_SANDBOX=false` + `--allow-host-sandbox` | `true` (flag wins) |
| nothing | `false` (distribution default; host plans rejected with 422) |
