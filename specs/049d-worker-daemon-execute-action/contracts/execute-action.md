# Contract — `execute_action` Dapr route

## 1. Route

| Item | Value |
| --- | --- |
| Dapr service invocation name | `execute_action` |
| Registered by | `(*WorkerDaemon).RegisterHandlers` |
| Handler | `(*WorkerDaemon).handleExecuteActionInvocation` |
| Content type | `application/json` (`marshalInvocationContent`) |
| Method name | `(*WorkerDaemon).ExecuteAction(ctx, ExecuteActionRequest)` |

`RegisterHandlers` doc comment lists `execute_action` alongside `ping`, `start_node`,
`abort_node`, `run_merge_candidate`, `abort_merge`, and `cleanup_run`.

## 2. Request payload

```json
{
  "process_id": "proc-1",
  "run_id": "run-1",
  "host_node_addr": "build.step",
  "epoch": 3,
  "step_index": 2,
  "action": {"type": "git_push", "name": "push", "key": ""},
  "config": {"type_json": {...}, "value_json": {...}, "unknown": false},
  "caller": {"type_json": {...}, "value_json": {...}},
  "env_refs": {"GREETING": "SOFA_TEST_GREETING"},
  "timeout_nanoseconds": 60000000000,
  "retry": {"lifecycle_retries": 2, "interval": 1000000000},
  "has_retry": true,
  "tool_id": "greet",
  "tool": {...plan.ToolSpec...},
  "sandbox_address": "tools",
  "sandbox": {"Runtime": "host", "Network": "host"},
  "source_credentials": {"source.repo": {"token_ref": "GH_TOKEN"}},
  "bundle_dir": "/tmp/bundle",
  "imports_dir": "/tmp/imports",
  "workspace_dir": "/tmp/ws",
  "skill_dirs": ["/tmp/skills"]
}
```

`config` and `caller` are **already evaluated** cty values. `env_refs` and
`source_credentials` carry names only.

## 3. Response payload

```json
{
  "process_id": "proc-1",
  "run_id": "run-1",
  "host_node_addr": "build.step",
  "epoch": 3,
  "step_index": 2,
  "accepted": true,
  "output": {"type_json": {...}, "value_json": {...}},
  "attempts": 1,
  "duration_nanoseconds": 12345678,
  "updated_url": "https://github.com/acme/widget/pull/7",
  "updated_branch": "feat/x",
  "updated_sha": "0123..."
}
```

`output` is always present; `unknown: true` with no type means "no value". `updated_*` are
omitted (empty) when the output has no matching attribute.

## 4. Validation order (deterministic, fail-fast)

| # | Check | Error |
| --- | --- | --- |
| 1 | `trim(RunID) != ""` && `Action.Type != ""` && `Action.Name != ""` | `daemon: execute_action requires run_id, action.type, and action.name` |
| 2 | `ProcessID` empty **or** equals active `processID` (read under `d.mu`) | `daemon: execute_action process_id mismatch: expected %q, active %q` |
| 3 | `Action.Type != tool` **or** `DevMode` **or** `trim(Sandbox.Runtime) != "host"` | `daemon: action %s: sandbox %q uses runtime %q, which is only allowed in single-node "sofa server --dev" mode` |
| 4 | `Config` decodes | `daemon: execute_action decode config: %w` |
| 5 | `Caller` decodes (when present) | `daemon: execute_action decode caller: %w` |
| 6 | executor runs | handler error returned unchanged |

Check 3 runs **before** any executor, engine, or container is constructed, so a rejected host tool
has zero side effects. It applies only to `action "tool"`; non-tool actions may carry a `Sandbox`
object without being rejected.

Checks 4–5 happen after ownership and dev gating so a foreign process never causes decode work and
an unauthorized host tool never touches an engine.

## 5. Error catalogue

| Situation | Message |
| --- | --- |
| missing identity | `daemon: execute_action requires run_id, action.type, and action.name` |
| wrong owner | `daemon: execute_action process_id mismatch: expected %q, active %q` |
| host sandbox, non-dev | `daemon: action %s: sandbox %q uses runtime %q, which is only allowed in single-node "sofa server --dev" mode` |
| config decode | `daemon: execute_action decode config: %w` |
| caller decode | `daemon: execute_action decode caller: %w` |
| empty payload | `daemon: execute_action request is required` |
| invalid JSON | `daemon: decode execute_action request: %w` |
| handler failure | unchanged from 049a/b/c (`action <addr>: ...`, secrets redacted) |

## 6. Obligations for slice 050

1. **Idempotency token**: 050 must send `RunID`, `HostNodeAddr`, `Epoch`, `StepIndex` unchanged and
   persist the same tuple in `AfterStepRecord`. `ExecuteAction` echoes all four verbatim; it does
   not assign or rewrite them.
2. **Epoch fencing**: the daemon does not fence epochs itself. 050's caller must have validated
   `Epoch` against the active checkpoint before invoking; a stale epoch is not detected here.
3. **Updated semantics**: `UpdatedURL`/`UpdatedBranch`/`UpdatedSHA` are *suggestions* derived from
   the output object. `UpdatedSHA` is empty when the action did not produce a commit (e.g. a
   `github_pr` on an existing branch without `head_sha`). 050 must not treat an empty value as an
   error; it must fall back to its own known SHA when persisting.
4. **Attempts**: `Attempts` is the 049a executor attempt count (already including retries). 050
   records it as-is and must not re-run retries on a non-nil error without its own idempotency key.
5. **No secrets**: 050 must never echo `source_credentials` values; the wire only carries refs, and
   the response never includes resolved values.
