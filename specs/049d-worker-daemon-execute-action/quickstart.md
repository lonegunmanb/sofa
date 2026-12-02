# Quickstart — `execute_action`

## 1. Host tool (dev mode only)

Logical action config is `{}` (actions always have `config {}`), and the tool binding carries the
`tool_id`/`sandbox_address`. A client encodes cty values with `ctyjson.MarshalType`/`ctyjson.Marshal`
and base64-free `json.RawMessage` embedding, e.g. `{"type_json": <type>, "value_json": <value>}`.

```json
{
  "run_id": "run-1",
  "host_node_addr": "build.step",
  "epoch": 3,
  "step_index": 1,
  "process_id": "<daemon process id>",
  "action": {"type": "tool", "name": "notify"},
  "config": {"type_json": {}, "value_json": {}},
  "env_refs": {"GREETING": "SOFA_TEST_GREETING"},
  "tool_id": "greet",
  "sandbox_address": "tools",
  "sandbox": {"Runtime": "host", "Network": "host"},
  "bundle_dir": "/tmp/sofa/bundle",
  "workspace_dir": "/tmp/sofa/workspace"
}
```

`tool` must be the resolved `plan.ToolSpec`; for a host run with a fixture tool:

```json
"tool": {
  "id": "greet",
  "kind": "external",
  "program": ["/bin/sh", "-c", "printf '{\"echo\":\"%s\"}' \"$GREETING\""],
  "input_type": <ctyjson.MarshalType(cty.EmptyObject)>,
  "output_type": <ctyjson.MarshalType(cty.Object({"echo": cty.String}))>
}
```

Expected output: `{"echo":"hello"}` when `SOFA_TEST_GREETING=hello` is visible to the daemon's
`ActionLookupEnv`.

## 2. `git_push`

```json
{
  "run_id": "run-1",
  "host_node_addr": "build.step",
  "epoch": 3,
  "step_index": 2,
  "action": {"type": "git_push", "name": "push"},
  "config": {
    "type_json": <object type>,
    "value_json": {
      "from": {"kind": "worker", "name": "caller", "commit_sha": "<40 hex>"},
      "into": {"kind": "source", "address": "source.repo", "url": "https://example.com/repo.git", "branch": "main"},
      "ref": "feat/push",
      "force_with_lease": false
    }
  }
}
```

Response adds `"updated_url": "https://example.com/repo.git"`,
`"updated_branch": "feat/push"`, `"updated_sha": "<40 hex>"`.

## 3. `github_pr`

```json
{
  "run_id": "run-1",
  "host_node_addr": "build.step",
  "epoch": 3,
  "step_index": 3,
  "action": {"type": "github_pr", "name": "open"},
  "config": {
    "value_json": {
      "from": {"kind": "worker", "name": "caller", "commit_sha": "<40 hex>", "work_branch": "sofa/work/run/caller"},
      "into": {"kind": "source", "address": "source.repo", "url": "https://github.com/acme/widget.git", "branch": "main"},
      "head_branch": "feat/x",
      "base_branch": "main",
      "title": "T",
      "body": "B"
    }
  },
  "source_credentials": {"source.repo": {"token_ref": "GH_TOKEN"}}
}
```

The token value is read from `GH_TOKEN` by the daemon's `ActionLookupEnv`; it never crosses the
wire. Expected output: `{pr_number, pr_url, head_branch, base_branch, head_sha}` with
`updated_url = pr_url`, `updated_branch = head_branch`, `updated_sha = head_sha`.

## 4. Container tool (non-dev allowed)

Same as §1 but `"sandbox": {"Runtime": "podman", "Image": "alpine:latest", "Network": "none"}`.
Each attempt spawns one ephemeral container:

```
podman run --rm --init -w /workspace --network none -e HOME=/tmp/sofa-home \
  --name sofa-action-<12> -v <bundle>:/.sofa/bundle:ro -v <imports>:/.sofa/imports:ro \
  -v <tools>:/.sofa/tools:ro -v <ws>:/workspace <image> <command...>
```

## 5. Verification

```bash
gofmt -l .
go vet ./...
go test ./internal/worker/daemon/ -run 'TestWorkerDaemon_ExecuteAction|TestActionWireValue|TestOneShotContainerRunner' -count=1 -v
go test ./internal/action/runtime/ -count=1
go test ./... -count=1
go test -tags integration ./internal/action/runtime/... -count=1
```

Negative check — a non-dev daemon rejects a host tool **before** running it:

```bash
go test ./internal/worker/daemon/ -run TestWorkerDaemon_ExecuteActionRejectsHostToolSandboxWhenNotDevMode -count=1 -v
```

Expected error:

```
daemon: action action.tool.notify: sandbox "tools" uses runtime "host", which is only allowed in single-node "sofa server --dev" mode
```
