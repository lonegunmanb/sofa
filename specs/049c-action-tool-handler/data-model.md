# Data Model — Slice 049c

All new package-level identifiers are prefixed `ToolAction`/`toolAction` unless the slice brief
names them explicitly (`ToolHandlerOptions`, `NewToolHandler`, `ToolCompiler`, `ContainerRunner`,
`ContainerRunRequest`, `ContainerRunResult`).

## 1. Binding resolution

```go
type ToolActionBinding struct {
    ToolID         string // plan-time `tool` reference ("" => permanent error)
    SandboxAddress string // plan-time `sandbox` block address (e.g. "sandbox.go_env")
}

type ToolHandlerOptions struct {
    // Binding resolves the plan-time binding for one action instance.
    Binding      func(ActionAddress) (ToolActionBinding, bool)
    Tools        func(toolID string) (plan.ToolSpec, bool)
    Sandboxes    func(sandboxAddress string) (sandboxspec.SandboxConfig, bool)
    Compiler     ToolCompiler                  // optional; default per-target toolActionCompiler
    HostEngine   sandboxruntime.Engine         // required when sandbox.Runtime == "host"
    Container    ContainerRunner               // required otherwise
    BundleDir    string
    ImportsDir   string
    WorkspaceDir string
    SkillDirs    []string
    LookupEnv    func(string) (string, bool)  // process resolver; only PATH/HOME-style base keys
    AllowHost    bool                          // mirrors --dev; 049d adds the daemon gate
}

func NewToolHandler(opts ToolHandlerOptions) Handler
// Type() == actionspec.TypeTool ("tool")
```

Resolution order inside `Execute`:

```
addr := Request.Address.String()
Binding(addr) ──miss / nil resolver → permanent "tool binding is not configured"
  toolID := strings.TrimSpace(binding.ToolID)
  toolID == ""            → permanent `action <addr>: tool id is empty`
  Tools(toolID)          → permanent `action <addr>: tool <toolID> is not registered`
  Sandboxes(sandboxAddr) → permanent `action <addr>: sandbox <sandboxAddr> is not registered`
```

`Request.Config` is **only** the evaluated tool input object; `tool_id`/`sandbox` come from the
exported plan node config (`planner/export.go::encodeActionConfig`) through `Binding`.

## 2. Tool compilation

```go
type ToolCompiler interface {
    Compile(ctx context.Context, spec plan.ToolSpec) (toolruntime.CompiledTool, error)
    TargetOS() string // "linux" required for container mode
}

type toolActionCompiler struct {
    targetOS   string
    targetArch string
    compiler   *toolruntime.Compiler
}
```

Defaults when `ToolHandlerOptions.Compiler == nil`:

| Mode | Default compiler | Reason |
| --- | --- | --- |
| host | `newToolActionCompiler(runtime.GOOS, runtime.GOARCH)` | binary must run in the host process tree |
| container | `newToolActionCompiler("linux", runtime.GOARCH)` | images are Linux; `toolruntime` emits `ContainerPath = /.sofa/tools/<id>` |

A provided compiler with `TargetOS() != "linux"` is rejected permanently in container mode.

## 3. One-shot container contract

```go
type ContainerRunRequest struct {
    Sandbox          sandboxspec.SandboxConfig
    HostWorkspaceDir string
    BundleDir        string
    ImportsDir       string
    ToolsDir         string
    Env              map[string]string // exactly Request.EnvVars
    Command          []string
    WorkingDir       string           // container path handed over by toolruntime
    Stdin            []byte
}

type ContainerRunResult struct {
    Stdout   string
    Stderr   string
    ExitCode int
}

type ContainerRunner interface {
    RunOnce(ctx context.Context, req ContainerRunRequest) (ContainerRunResult, error)
}
```

`RunOnce` obligations (implemented by 049d on top of `sandboxruntime.BuildRunArgs`):

- create a **fresh** unprivileged ephemeral container per call, never reuse it;
- `--rm --init`, no `Detached`, no supervisor/session, no `container_nesting`;
- workspace (`HostWorkspaceDir`) read-write, `BundleDir → /.sofa/bundle:ro`,
  `ImportsDir → /.sofa/imports:ro`, `ToolsDir → /.sofa/tools:ro`;
- run exactly one command, stream `Stdin`, capture `stdout`/`stderr`/`exit code`;
- destroy/remove the container before returning on success and failure.

The handler guarantees one `RunOnce` call per action attempt (`toolruntime.Executor.Invoke` calls
its exec adapter exactly once).

## 4. Environment model

```
Executor.materializeEnv(EnvRefs)              → Request.EnvVars   (049a)
toolActionChildEnv(addr, Request.EnvVars)     → validated copy    (049c)
    ├─ host:      Engine.Exec(env = EnvVars)  (base env PATH/HOME only)
    └─ container: ContainerRunRequest.Env = EnvVars
```

Validation (rejects before any compile/exec):

| Rule | Diagnostic |
| --- | --- |
| empty key | `action <addr>: env var name must not be empty` |
| `"="` in key | `action <addr>: env var name "<key>" must not contain "="` |
| NUL in key/value | `action <addr>: env var "<key>" must not contain NUL` |
| `SOFA_`/`DAPR_`/`PLUGIN_` prefix | `action <addr>: env var "<key>" is reserved for the sofa control plane` |
| `GIT_DIR`/`GIT_WORK_TREE`/`GIT_INDEX_FILE`/`GIT_TERMINAL_PROMPT` | `action <addr>: env var "<key>" is reserved for git` |

`Request.EnvRefs` is never consulted by the handler; `toolruntime.ToolBinding.EnvRefs` is always
`nil` and the scoped `LookupEnv` only resolves the already-materialised `EnvVars`.

## 5. Result mapping

```go
res, err := toolruntime.Executor.Invoke(ctx, toolruntime.ToolBinding{Spec: spec, Env: envVars}, argsJSON)
```

| Condition | Result |
| --- | --- |
| `err != nil` | retryable `action <addr> tool "<id>": <err>` |
| `!res.Accepted && len(res.Issues) > 0` | permanent `action <addr> tool "<id>" rejected input/output: <issues>` |
| `!res.Accepted && len(res.Issues) == 0` | retryable `action <addr> tool "<id>" failed: <handler error>` |
| `res.Accepted` but output null / type ≠ `spec.OutputType` | permanent `action <addr>: tool "<id>" returned invalid output type` |
| `res.Accepted` and type matches | `Result{Output: res.ValidatedOutput}` |

`Attempts`/`Duration` stay zero; `Terminate` stays false; `Timeout` stays zero.

All messages pass through `toolActionRedact(envVars, text)` so a tool that echoes a secret to
stderr can never surface it in an error.

## 6. Argument marshalling

```go
cty.NilVal or null       → cty.EmptyObjectVal
!IsKnown()               → permanent "tool config contains unknown values"
!Type().IsObjectType()   → permanent "tool config must be an object"
!IsWhollyKnown()         → permanent "tool config contains unknown values"
otherwise                → ctyjson.Marshal(config, config.Type())
```

The resulting JSON object is the tool's single JSON argument; `toolruntime` re-validates it against
`InputType`, `InputSchema` constraints and `postcondition`s.
