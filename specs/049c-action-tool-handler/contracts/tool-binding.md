# Contract — tool binding resolvers (049c ⇄ 049d)

## 1. Why resolvers exist

`Request` (049a) is sealed: it carries `Address`, `Type`, `Config`, `Caller`, `EnvRefs`,
`EnvVars`, `Timeout`, `Retry`, `HasRetry`, `WorkDir`, `LookupEnv`, `Git`. For `action "tool"`,
`Request.Config` is the **evaluated tool input object**, so the plan-time `tool` reference and the
`sandbox` block are not present at execution time.

They are present in the exported plan node config:

```go
// internal/planner/export.go::encodeActionConfig
cty.ObjectVal(map[string]cty.Value{
    "type", "name", "timeout_nanoseconds", "timeout_raw", "env_refs",
    "tool_id", "sandbox", "has_retry", "retry", "has_config", "config_expr", "each",
})
```

A single `Handler` instance serves every `action "tool"` instance of a run, therefore all
per-action data must be resolved **by address** at execution time.

## 2. Resolver contracts

```go
// ToolActionBinding is the plan-time binding of one action instance.
type ToolActionBinding struct {
    ToolID         string
    SandboxAddress string
}

type ToolHandlerOptions struct {
    // Binding maps the golden action address to its plan-time tool binding.
    Binding      func(ActionAddress) (ToolActionBinding, bool)
    // Tools resolves the exported go_tool/external_tool spec by tool id.
    Tools        func(toolID string) (plan.ToolSpec, bool)
    // Sandboxes resolves the exported sandbox config by sandbox block address.
    Sandboxes    func(sandboxAddress string) (sandboxspec.SandboxConfig, bool)
    ...
}
```

Rules:

- `Binding` is called with `Request.Address` (type/name/`for_each` key) and returns `false` when
  the address is not part of the run → permanent `action <addr>: tool binding is not configured`.
- `ToolID` is trimmed; empty → permanent `action <addr>: tool id is empty`.
- `Tools` receives the trimmed `ToolID`; `false` → permanent
  `action <addr>: tool "<id>" is not registered`.
- `Sandboxes` receives the trimmed `SandboxAddress`; `false` →
  permanent `action <addr>: sandbox "<address>" is not registered`.
- Resolvers MUST be read-only and safe for concurrent calls: several action instances may execute
  in parallel through the same handler.
- The handler never mutates the returned `plan.ToolSpec` or `sandboxspec.SandboxConfig`.

## 3. 049d wiring obligation

049d (`internal/worker/daemon`, `executor.go` wiring) MUST:

1. Parse the exported plan node config for every `action "tool"` node and build a
   `map[ActionAddress]ToolActionBinding` keyed by
   `ActionAddress{Type: "tool", Name: node name, Key: each key}`. Feed it to `Binding`.
2. Build `Tools` from the exported plan tool map (`plan.Plan.Tools()` / node `tool_id`) and
   `Sandboxes` from the exported run sandbox map.
3. Construct the handler once per run:
   `NewToolHandler(ToolHandlerOptions{...})` and append it to `BuiltinHandlers`.
4. Provide `Container`: production `RunOnce` built on `sandboxruntime.BuildRunArgs` with
   `Entrypoint`/`Args` (modelled on `internal/harness/runtime/container_runner.go`), a unique
   container name per call, `--rm --init`, workspace read-write, bundle/imports/tools read-only,
   and guaranteed removal on every return path.
5. Provide `HostEngine` for `sandbox.runtime == "host"` and set `AllowHost = DevMode`. 049d also
   rejects host sandboxes at the daemon boundary when `!DevMode` (defence in depth; this handler
   already enforces it).
6. Pass `BundleDir`, `ImportsDir`, `WorkspaceDir`, `SkillDirs` from the run context and set
   `LookupEnv` to the same process resolver the `Executor` uses. `LookupEnv` is only consulted for
   the `PATH`/`HOME` style base env of a host-mode child (the handler never calls `os.Environ()`),
   and it never resolves `source.token_ref` / `source.ssh_key_ref` — those stay 049a/049d concerns.
7. Construct the production `HostEngine` as usual; the handler clones it and replaces `BaseEnv`
   with the PATH/HOME-only function above, so the full host environment can never reach a tool.

## 4. Non-goals

- 049c does not register the handler in `BuiltinHandlers`, does not touch the daemon, and does not
  parse `.sofaplan` payloads.
- 049c does not implement a production `ContainerRunner`; the integration test provides a
  Podman-backed runner only to prove the contract.
