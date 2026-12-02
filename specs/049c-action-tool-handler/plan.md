# Implementation Plan — Slice 049c

**Feature**: `specs/049c-action-tool-handler/`
**Blueprint authority**: `docs/stage5/049-action-runtime-tool-and-git-github-builtins.md` §2, §3.1, §4
**Contract authority**: `docs/hcl-contract.md` §6 (`action` block: `env_refs`, `config {}`)

## 1. Package / file layout

```
internal/action/runtime/
  tool_handler.go               # ToolHandlerOptions, NewToolHandler, toolActionHandler,
                                #   ToolActionBinding, ToolCompiler, ContainerRunner,
                                #   env validation/redaction, config marshalling, result mapping
  tool_handler_test.go          # Tier 1: in-memory fakes (T001–T015)
  action_integration_test.go    # Tier 2 (`//go:build integration`): real go toolchain + Podman (T016)
specs/049c-action-tool-handler/
  spec.md research.md data-model.md plan.md quickstart.md tasks.md
  contracts/tool-action.md contracts/tool-binding.md
```

Deliberately absent: `BuiltinHandlers` registration, daemon `--dev` gate, plan-node config parsing
and the production `ContainerRunner` (all 049d). `executor.go`, `git_push_handler*.go`,
`github_*`, `internal/tool/runtime`, `internal/sandbox/runtime`, `internal/harness/runtime`,
`internal/planner` and `internal/worker` are consumed read-only.

## 2. Execution flow

```
Execute(ctx, req)
  ├─ binding:  opts.Binding(req.Address)     ── miss → permanent
  │            toolID = trim(binding.ToolID) ── "" → permanent "tool id is empty"
  │            opts.Tools(toolID)            ── miss → permanent "is not registered"
  │            opts.Sandboxes(addr)          ── miss → permanent "sandbox ... not registered"
  ├─ config:   requestConfigJSON(req.Config)  ── NilVal → {} | unknown → perm | non-object → perm
  ├─ env:      validateToolActionEnv(req.EnvVars) ── invalid → permanent (keys only)
  ├─ host:     sandbox.Runtime == "host"
  │             AllowHost? / HostEngine? / workspace?
  │             prepareToolAction(host=true, targetOS=runtime.GOOS, targetArch=runtime.GOARCH)
  │             toolruntime.NewExecutor(host adapter, scoped LookupEnv)
  └─ container: ContainerNesting? / Container? / compiler.TargetOS()=="linux"?
                prepareToolAction(host=false, targetOS="linux", targetArch=runtime.GOARCH)
                toolruntime.NewExecutor(container adapter)
  ├─ argsJSON := ctyjson.Marshal(req.Config, req.Config.Type())
  ├─ res, err := exec.Invoke(ctx, binding, argsJSON)
  └─ map: err → retryable | issues → permanent | no issues → retryable |
          bad ValidatedOutput type → permanent | Result{Output: res.ValidatedOutput}
```

## 3. Design decisions

### 3.1 Why `Binding` resolvers exist (and are not a `Request` change)

`Request` is sealed by 049a and 049c must not edit `executor.go`. For `action "tool"`,
`Request.Config` is the **evaluated tool input object**; the plan-time `tool = go_tool.x` and
`sandbox = sandbox.y` references live only in the exported plan node config
(`internal/planner/export.go::encodeActionConfig` writes `tool_id` and `sandbox`). One handler
instance serves every `action "tool"` instance of a run, so the binding must be resolved by
`ActionAddress` at execution time. Resolving the address (rather than accepting a raw tool id)
keeps the "empty tool id" diagnostic and the "not registered" diagnostics address-scoped, matching
049a's `action <addr>: ...` style. 049d owns building the address→binding map from the plan.

### 3.2 Why a `ContainerRunner` interface exists

`sandboxruntime.Engine` (`DetectPlatform`, `Exec`, `RunGatekeepers`) is a **long-lived session
engine**: it addresses a container by name and has no one-shot `run-and-remove` primitive that
mounts workspace read-write plus bundle/imports/tools read-only under the `/.sofa/*` layout and
returns stdout/stderr/exit code. Re-implementing that inside the handler would duplicate argument
construction and violate the "call, never re-derive" rule. A narrow `ContainerRunner` (one request
in, one result out, container gone on return) makes the one-container-per-attempt guarantee
structurally testable and lets 049d implement the production runner on
`sandboxruntime.BuildRunArgs`, exactly as `internal/harness/runtime/container_runner.go` does for
foreground harness sessions.

### 3.3 Reuse map (no re-implementation)

| Need | Reused from |
| --- | --- |
| Tool compilation / caching / container path | `toolruntime.Compiler` (`Compile`), `toolruntime.CompiledTool`, `toolruntime.StateToolsDir`, `toolruntime.ContainerToolsDir` |
| Envelope parsing, JSON validation, postconditions, `Accepted` | `toolruntime.NewExecutor(...).Invoke` → `toolruntime.InvocationResult` |
| Bundle relocation for `external_tool` | `toolruntime` (bundle relocation inside `Invoke`) |
| Host base-env sanitation | `sandboxruntime.SanitizeHostBaseEnv` |
| Container argument construction (049d runner) | `sandboxruntime.BuildRunArgs`, `RelocateBundleCommandArgs`, `ResolveContainerWorkDir`, `DefaultContainerWorkingDir` |
| Typed value marshalling | `ctyjson.Marshal`, `cty.EmptyObjectVal`, `ctyjson.UnmarshalType` |
| Action type constant | `actionspec.TypeTool` |
| Permanent classification | `Permanent`, `PermanentError`, `IsPermanent` (049a) |
| Deterministic env iteration | `sortedKeys` (049a) |

### 3.4 Credential isolation argument

The handler has **no** path to a credential:

- It never reads `req.EnvRefs`; it never calls `git.AuthConfig` / `ConfigActor`.
- It never injects `source.token_ref`, `source.ssh_key_ref`, `GITHUB_TOKEN`, Dapr/control-plane
  tokens, or the ambient process environment.
- `toolruntime.ToolBinding{Env: req.EnvVars, EnvRefs: nil}` means `toolruntime`'s
  `materializeExternalToolEnv` has nothing extra to add, and the scoped `LookupEnv` returns values
  only from `req.EnvVars`, so a stray `EnvRefs` entry cannot reach the host.
- Because `toolruntime.buildHostToolEnv` merges the full `SanitizeHostBaseEnv(os.Environ())` when
  it builds its own base env, the host adapter dispatches through an engine whose base env is
  filtered to `PATH`/`HOME`. That base env is rebuilt through the injected
  `ToolHandlerOptions.LookupEnv` (never `os.Environ()`), so the handler itself cannot observe the
  process environment — asserted by T004 with `t.Setenv("SOFA_TEST_HOST_SECRET", "leak")`.
- Container mode forwards the `ContainerRunRequest.Env` **copy** of `req.EnvVars` after key/value
  validation, never `toolruntime`'s computed env map.
- All error strings pass through value redaction so token material cannot leak into logs
  (`Result.Error`, retry diagnostics, diary messages).

### 3.5 Retry / permanent classification

| Outcome | Class | Rationale |
| --- | --- | --- |
| unresolvable binding / tool / sandbox, empty tool id | permanent | plan is wrong; retrying cannot help |
| non-object or unknown config | permanent | the model produced unusable input; a retry storm is harmful |
| invalid env key | permanent | declared config error |
| `--dev` missing, nil engine, nil runner, nesting, missing bundle dir, non-linux compiler | permanent | wiring error |
| compile / stage failure | retryable | toolchain or filesystem contention can be transient |
| `toolruntime.Invoke` error (transport) | retryable | container/host dispatch failed |
| `Accepted=false` **with** `Issues` (input rejection, escape rejection, `postcondition`) | permanent | deterministic model/postcondition rejection |
| `Accepted=false` **without** `Issues` (non-zero exit, malformed envelope) | retryable | process failure may be flaky |
| `ValidatedOutput` null / wrong type | permanent | tool/spec mismatch |

`Result.Attempts`/`Duration` are owned by `Executor`; the handler returns only `Output` and
`binding.Terminate == false`, `binding.Timeout == 0`. Retries therefore cost exactly one
`RunOnce` per attempt (T012).

### 3.6 Error catalogue

See `contracts/tool-action.md` §7 (single source; the handler implements it verbatim).

## 4. Constitution Check

| Principle | Evidence |
| --- | --- |
| I. Spec-first | `spec.md`, `plan.md`, `research.md`, `data-model.md`, `contracts/`, `tasks.md`, `quickstart.md` authored before code |
| II. Test-first (TDD) | `tasks.md` lists T001–T015 before the implementation task; each was run red then green |
| III. No upstream re-implementation | §3.3 reuse map; `toolruntime`/`sandboxruntime`/`golden` called, not copied |
| IV. Runtime safety invariants | Credential isolation argument §3.4; one container per attempt §3.2; typed output check §3.5 |
| V. Scope discipline | Only the allow-listed files touched; `executor.go`/`git_push_handler*`/`github_*`/daemon untouched |
| VI. Verification gates | §5 evidence below |

## 5. Verification gates (evidence)

```
$ gofmt -l .
(no output)

$ go vet ./...
(no output)

$ go test ./... -count=1
(see §5.1)

$ go test -tags integration ./internal/action/runtime/... -count=1
(see §5.2)

$ go test ./internal/action/runtime/ -run 'TestActionExecutor|TestGitPush' -count=1
(see §5.3)
```

### 5.1 `go test ./... -count=1`

Host: `linux/amd64`, Go 1.27.3. Result: **PASS** (every package `ok`, no `FAIL`, no skips
introduced by this slice). Tier 1 covers T001–T015 in `tool_handler_test.go`:

```
$ go test ./internal/action/runtime/ -run ToolAction -count=1 -v
--- PASS: TestToolActionBindingErrors (0.00s)              # T001
--- PASS: TestToolActionConfigValidation (0.00s)           # T002
--- PASS: TestToolActionEmptyConfigMarshalsEmptyObject     # T003
--- PASS: TestToolActionHostEnvIsolation (0.00s)           # T004
--- PASS: TestToolActionContainerEnvIsolation (0.00s)      # T005
--- PASS: TestToolActionHostGuards (0.00s)                 # T006
--- PASS: TestToolActionHostGoToolStaging (0.00s)          # T007
--- PASS: TestToolActionContainerGoTool (0.00s)            # T008
--- PASS: TestToolActionContainerExternalTool (0.00s)      # T009
--- PASS: TestToolActionContainerGuards (0.00s)            # T010
--- PASS: TestToolActionModelRejectionIsPermanent (0.00s)  # T011
--- PASS: TestToolActionTransportFailureRetries (0.01s)    # T012
--- PASS: TestToolActionPostconditionViolation (0.00s)     # T013
--- PASS: TestToolActionTypedOutput (0.00s)                # T014
--- PASS: TestToolActionNeverLeaksEnvValues (0.00s)        # T015
ok  github.com/lonegunmanb/sofa/internal/action/runtime  0.032s
```

### 5.2 `go test -tags integration ./internal/action/runtime/... -count=1`

```
$ go test -tags integration ./internal/action/runtime/... -count=1 -v
=== RUN   TestToolActionIntegrationHostGoTool
--- PASS: TestToolActionIntegrationHostGoTool (0.09s)       # T016(a)
=== RUN   TestToolActionIntegrationContainerGoTool
    action_integration_test.go: podman is not installed
--- SKIP: TestToolActionIntegrationContainerGoTool (0.00s)  # T016(b,c)
PASS
ok  github.com/lonegunmanb/sofa/internal/action/runtime  0.099s
```

T016(a) exercises the real `toolruntime.NewCompiler`, a real `sandboxruntime.NewHostEngine`,
and asserts the typed `cty` output (`message` from the tool argument, `from_env` from
`API_KEY` in `Request.EnvVars`, `injected` empty despite
`t.Setenv("SOFA_TEST_HOST_SECRET", "leak")`). T016(b)/(c) skip on this host because `podman`
is not installable from the configured package sources; the test builds its runner from
`sandboxruntime.BuildRunArgs` (`--rm --init`, read-only `/.sofa/{bundle,imports,tools}`,
no detach) and asserts the container name is gone after `RunOnce` plus an empty
`podman ps -a --filter name=sofa-toolaction-it-`.

### 5.3 049a regression

```
$ go test ./internal/action/runtime/ -run 'TestActionExecutor|TestGitPush' -count=1
ok  github.com/lonegunmanb/sofa/internal/action/runtime  0.016s
```

Executed after every edit that touched shared execution flow; no 049a/049b behaviour changed.
