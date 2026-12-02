# Contract — `action "tool"` runtime handler

## 1. Surface

```go
func NewToolHandler(opts ToolHandlerOptions) Handler
func (h *toolActionHandler) Type() string // actionspec.TypeTool == "tool"
```

`BuiltinHandlers` is **not** modified by this slice; 049d appends `NewToolHandler(...)`.

## 2. `config {}` semantics

`Request.Config` is the runtime-evaluated tool **input object** — it is exactly what the tool's
`InputType`/`InputSchema` describes. It never contains `tool_id`, `sandbox` or action metadata.

| `Request.Config` | Behaviour |
| --- | --- |
| `cty.NilVal` / null object | marshalled as `{}` |
| object, wholly known | `ctyjson.Marshal(config, config.Type())` |
| non-object (string, list, tuple, number, …) | permanent `action <addr>: tool config must be an object` |
| unknown value or unknown member | permanent `action <addr>: tool config contains unknown values` |

No compile, staging, engine call or container run happens for an invalid config.

## 3. Host vs container matrix

| Property | `sandbox.runtime == "host"` | any other runtime |
| --- | --- | --- |
| Gate | `AllowHost` must be true (049d also rejects non-`--dev` daemons) | none |
| Engine | `sandboxruntime.Engine` (`HostEngine`), nil → permanent error | `ContainerRunner`, nil → permanent error |
| `container_nesting` | ignored (host has no nesting) | `!= nil` → permanent error |
| Workspace | `Request.WorkDir` | `HostWorkspaceDir = Request.WorkDir` |
| `go_tool` target | host `GOOS`/`GOARCH` | `linux`/`runtime.GOARCH` (compiler `TargetOS` must be `linux`) |
| Tools dir | `<WorkDir>/.sofa-tools` → `HostToolsDir` | `<WorkDir>/.sofa-tools` → `ToolsDir` (`/.sofa/tools:ro`) |
| `external_tool` | `BundleDir` required | `BundleDir` optional; mounted when set |
| Program path | relocated host path under `BundleDir` | `/.sofa/bundle/<rel>` |
| Working dir | workspace-relative host path | `/workspace` or `/workspace/<tool working_dir>` |
| Lifetime | one `Engine.Exec` per attempt | one fresh `RunOnce` container per attempt |

## 4. Environment isolation invariant

- The child environment is **exactly** `Request.EnvVars` (materialised `action.env_refs`).
- `Request.EnvRefs` is never read, `ToolBinding.EnvRefs` is always `nil`.
- No `source.token_ref`, `source.ssh_key_ref`, Dapr/control-plane token, `GITHUB_TOKEN` ambient
  value or other host variable is injected.
- Host mode: `Engine.Exec` is called with `Request.EnvVars` only. When the injected engine is a
  concrete `*sandboxruntime.HostEngine`, the handler dispatches through a clone whose `BaseEnv`
  reproduces `SanitizeHostBaseEnv` semantics (`PATH`/`HOME` style keys only) by querying the
  injected `ToolHandlerOptions.LookupEnv`; the handler never calls `os.Environ()`, so the ambient
  process environment is unobservable to it. 049d MUST inject the same process resolver the
  Executor uses (default `os.LookupEnv`); only `PATH`/`HOME` style keys are ever queried.
- Container mode: `ContainerRunRequest.Env` is a defensive copy of `Request.EnvVars`.
- Invalid entries are rejected before any compile/exec: `"="` in a key, NUL, control-plane
  prefixes (`SOFA_`, `DAPR_`, `PLUGIN_`) and git transaction keys.
- Every handler error is redacted against `Request.EnvVars` values.

## 5. One-shot container lifecycle

`ContainerRunner.RunOnce(ctx, req)` is the only lifecycle entry point:

1. creates a fresh unprivileged ephemeral container;
2. mounts the workspace read-write and bundle/imports/tools read-only;
3. sets `--rm --init`, never detached, no supervisor/session, no nested engine;
4. runs exactly one command, streams `Stdout`/`Stderr`/`ExitCode`;
5. destroys/removes the container before returning (success or error).

The handler never reuses a container: one attempt → one `Invoke` → one exec adapter call →
one `RunOnce`.

## 6. Envelope / postcondition / typed-output rules

| Tool result | Handler outcome |
| --- | --- |
| `Accepted=false` + `Issues` (input rejection, `QuotePaths`, `postcondition`) | `Permanent("action <addr> tool \"<id>\" rejected input/output: <code: message>")` |
| `Accepted=false`, no `Issues` (spawn error, non-zero exit, malformed envelope, output mismatch) | retryable `action <addr> tool "<id>" failed: <handler error>` |
| `Accepted=true`, `ValidatedOutput` null or type ≠ `spec.OutputType` | `Permanent("action <addr>: tool \"<id>\" returned invalid output type")` |
| `Accepted=true`, type equal | `Result{Output: ValidatedOutput}` |

`postcondition` failures are produced by `toolruntime` as `postcondition_failed` issues carrying
the declared `error_message`; the handler surfaces that message verbatim (after redaction).

## 7. Error catalogue

| Condition | Message | Classification |
| --- | --- | --- |
| nil `Binding` resolver / resolver miss | `action <addr>: tool binding is not configured` | permanent |
| empty tool id | `action <addr>: tool id is empty` | permanent |
| tool id not resolvable | `action <addr>: tool "<id>" is not registered` | permanent |
| sandbox address not resolvable | `action <addr>: sandbox "<address>" is not registered` | permanent |
| non-object config | `action <addr>: tool config must be an object` | permanent |
| unknown config member | `action <addr>: tool config contains unknown values` | permanent |
| config marshal failure | `action <addr>: marshal tool config: <err>` | permanent |
| host runtime without `--dev` | `action <addr>: sandbox runtime "host" requires --dev` | permanent |
| nil host engine | `action <addr>: host tool execution requires a host engine` | permanent |
| external tool without bundle | `action <addr>: external tool "<id>" requires a bundle directory` | permanent |
| nesting requested | `action <addr>: tool actions do not support sandbox container_nesting` | permanent |
| nil container runner | `action <addr>: container tool execution requires a container runner` | permanent |
| invalid env entry | `action <addr>: tool env key "<key>" is invalid: <reason>` | permanent |
| nil compiler injected | `action <addr>: tool compiler is not configured` | permanent |
| compiler without target platform | `action <addr>: tool compiler target platform is not configured` | permanent |
| compiler not linux-targeted | `action <addr>: tool compiler target OS "<os>" must be "linux"` | permanent |
| missing per-attempt workspace | `action <addr>: tool action requires a per-attempt workspace directory` | permanent |
| compile failure | `action <addr>: compile tool "<id>": <err>` | retryable |
| stage failure | `action <addr>: stage tool "<id>": <err>` | retryable |
| `Invoke` error | `action <addr> tool "<id>": <err>` | retryable |
| model rejection | `action <addr> tool "<id>" rejected input/output: <issues>` | permanent |
| transport/exit failure | `action <addr> tool "<id>" failed: <handler error>` | retryable |
| invalid output type | `action <addr>: tool "<id>" returned invalid output type` | permanent |
