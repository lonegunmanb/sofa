# Research — Slice 049c

Evidence gathered from the repository **before** sizing or writing code. Every capability below
is reused, never re-implemented.

## 1. `internal/tool/runtime`

| Symbol | File | Finding |
| --- | --- | --- |
| `Compiler.Compile(ctx, plan.ToolSpec) (CompiledTool, error)` | `compiler.go` | Wraps inline source, validates dependencies, caches by `sha256(source+deps+targetOS+targetArch+goVersion)`, emits `BinaryPath`, `ContainerPath = /.sofa/tools/<id>`, `TargetOS`, `TargetArch`. Cache is process-wide by default (`os.TempDir()/sofa-tool-cache`) so repeated action attempts reuse the binary. |
| `CompilerOptions{TargetOS, TargetArch, CacheDir, BuildFunc}` | `compiler.go` | `TargetOS` defaults to `runtime.GOOS`; container executions must pass `"linux"` + `runtime.GOARCH`. |
| `StageToolsDir(ctx, dir, []CompiledTool)` | `compiler.go` | Hard-links/copies `<dir>/<toolID><suffix>` with `0o755`; rejects ids containing separators. Used for both host and container staging. |
| `NewExecutor(ExecutorOptions).Invoke(ctx, ToolBinding, argsJSON)` | `executor.go` | Owns `parseStrictJSONObject`, `ctyjson.Unmarshal(InputType)`, `tool/spec` constraint validation, envelope parsing (`parseStrictGoToolResponse` / `parseSingleJSONValue`), output constraint validation, `QuotePaths` verification and `postcondition` evaluation. |
| `InvocationResult{Accepted, ValidatedOutput, Issues, ToolOutput}` | `executor.go` | `modelRejectionResult` returns `Accepted=false` + `Issues`; `failureResult` returns `Accepted=false`, no issues and `HandlerError`. |
| `ToolBinding{Spec, Env, EnvRefs, Timeout, Terminate}` | `executor.go` | `Env` entries are injected verbatim; `EnvRefs` are resolved with the scoped `LookupEnv`. |
| `materializeExternalToolEnv(staticEnv, envRefs, lookupEnv)` | `executor.go` | Merges `Env` first then resolved `EnvRefs`; empty refs produce no secrets, so passing `EnvRefs = nil` guarantees only `Env`. |
| `buildHostToolEnv(overrides)` | `executor.go` | Host mode builds the env from `SanitizeHostBaseEnv(os.Environ())` **plus** overrides. This full host base environment must not reach an untrusted tool, so 049c passes `nil` env through the exec adapter and supplies a PATH/HOME-only base engine instead. |
| `NewPodmanContainerExec(engine, containerName)` | `executor.go` | Thin `Engine.Exec` adapter; `containerName == ""` dispatches to host in `DispatchEngine`. Confirms that host dispatch should call `Engine.Exec` rather than spawn processes. |
| Container `go_tool` command | `executor.go` | Hard-coded `[]string{containerToolsDir + "/" + spec.ID}` with `DefaultContainerWorkingDir`; `external_tool` uses `RelocateBundleCommandArgs` and `ResolveContainerWorkDir`. |
| Host `go_tool` command | `executor.go` | `filepath.Join(HostToolsDir, spec.ID + executableSuffix(runtime.GOOS))`; `external_tool` uses `RelocateBundleCommandArgsForHost`. |

## 2. `internal/sandbox/runtime`

| Symbol | File | Finding |
| --- | --- | --- |
| `Engine` | `spec.go` | `DetectPlatform`, `Exec(ctx, containerName, workDir, command, env, stdin)`, `RunGatekeepers`. No one-shot container API — this is why 049c needs the injected `ContainerRunner`. |
| `HostEngine.Exec` | `host.go` | Runs `exec.CommandContext` in an absolute `workDir`; `cmd.Env = mergeHostEnv(SanitizeHostBaseEnv(baseEnv()), env)`. `BaseEnv` is an exported field, so 049c can clone the engine with a restricted base env (PATH/HOME only) while keeping dispatch and exit-code semantics. |
| `SanitizeHostBaseEnv` | `host.go` | Strips sofa/git/`PLUGIN_` control keys but keeps every other host variable; it is not a credential filter. |
| `ResolveHostWorkingDir` / `ResolveContainerWorkDir` | `spec.go` | Workspace-relative resolution with `..`/drive/backslash rejection; container paths anchored under `/workspace`. |
| `RelocateBundleCommandArgs` / `...ForHost` | `spec.go` | Rewrites clean bundle-relative program args to `/.sofa/bundle/<rel>` or the host bundle path only when the file exists under the bundle and not under the workspace. |
| `BuildRunArgs(SessionMountLayout)` | `spec.go` | Emits `run --rm --init -w <dir> --network ... -e ... -v <bundle>:/ .sofa/bundle:ro`, `imports`, `tools`, `skills`, optional workspace writable-path mounts last. Validates explicit `Env` entries (`KEY=VALUE`). This is the production `ContainerRunner.RunOnce` building block (049d). |
| `SandboxConfig` | `sandbox/spec/schema.go` | `Runtime`, `Image`, `Network`, `Mounts`, `Resources`, `ContainerNesting`; `Validate` rejects host+image/mounts/resources. |
| `HostRuntime` | `sandbox/spec/schema.go` | `"host"` — the only runtime that bypasses containers. |

## 3. `internal/harness/runtime/container_runner.go`

Foreground one-shot pattern reused by the 049d `ContainerRunner`:

- `newContainerRunner` fills `SessionMountLayout` defaults, generates a unique `ContainerName`,
  then calls `sandboxruntime.BuildRunArgs(layout)`.
- `Start` uses `exec.Command(runtimeBin, r.runArgs...)` (not `CommandContext(startCtx)`), attaches
  stdout/stderr pipes and starts the CLI.
- `Kill` removes the container explicitly (`rm -f -t`), while `--rm` also guarantees removal on
  normal exit.
- Container IDs/names are per process, never reused.

## 4. `internal/planner/export.go::encodeActionConfig`

```go
cty.ObjectVal(map[string]cty.Value{
    "type", "name", "timeout_nanoseconds", "timeout_raw", "env_refs",
    "tool_id", "sandbox", "has_retry", "retry", "has_config", "config_expr", "each",
})
```

Confirms that `tool_id` and the sandbox block live in the **exported plan node config**, not in
`Request.Config`. 049c therefore needs an address-keyed binding resolver wired by 049d.

## 5. `internal/worker/runner` `toolExecForContainer`

```go
if containerID == "" { return toolruntime.NewPodmanContainerExec(dispatcher, "") }
return toolruntime.NewPodmanContainerExec(r.sandboxEngine(), containerID)
```

Confirms that host dispatch is `Engine.Exec(..., containerName: "", ...)` and that container
dispatch is an exec-in-an-existing-container adapter. 049c deliberately uses a **one-shot**
`ContainerRunner` instead, because tool actions have no session container.

## 6. `internal/action/runtime` (049a, merged)

- `Request` has no tool-id or sandbox field: `Address, Type, Config, Caller, EnvRefs, EnvVars,
  Timeout, Retry, HasRetry, WorkDir, LookupEnv, Git`.
- `Executor.Run` materialises `EnvRefs → EnvVars` **outside** the retry loop and creates/removes a
  per-attempt `WorkDir`; the handler never sees ambient env.
- `Permanent(err)` / `IsPermanent(err)` classify retries; `action <addr>` diagnostics use
  `ActionAddress.String()` with the `action ` prefix (e.g. `action action.git_push.publish`).
- Existing package-level identifiers to avoid: `knownString`, `configAttribute`,
  `optionalCredentialRef`, `sortedKeys`, `isMissingRemoteBranch`, `Permanent`, `IsPermanent`.

## 7. Consequences for the design

1. **Binding resolver is mandatory**: because `Request` is sealed and `Request.Config` is only the
   tool input, the handler cannot derive `tool_id`/`sandbox`. `ToolHandlerOptions.Binding`
   maps `ActionAddress → ToolActionBinding{ToolID, SandboxAddress}`; `Tools` and `Sandboxes`
   then resolve the specs. 049d wires all three from the exported plan node config.
2. **`ContainerRunner` interface is mandatory**: `sandboxruntime.Engine` only execs into an
   existing container. One-shot semantics (fresh container, `--rm --init`, destroy on return) are
   expressed as `ContainerRunner.RunOnce` and implemented by 049d on top of `BuildRunArgs`.
3. **Host env hardening**: `toolruntime`'s host env builder adds the whole sanitized host environ;
   049c bypasses it by passing exactly `Request.EnvVars` to `Engine.Exec` and cloning a concrete
   `*sandboxruntime.HostEngine` with a PATH/HOME-only `BaseEnv`.
4. **No golden re-implementation**: this slice never decodes HCL, builds a DAG or interprets
   `for_each`/`depends_on`/`precondition`/`dynamic`.
