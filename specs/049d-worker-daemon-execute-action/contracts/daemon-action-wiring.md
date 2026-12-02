# Contract — daemon → action-runtime wiring

## 1. `Options` additions

| Field | Type | Default when zero |
| --- | --- | --- |
| `ActionHostEngine` | `*sandboxruntime.HostEngine` | `sandboxruntime.NewHostEngine(HostEngineOptions{GitAdapter: opts.GitAdapter})` |
| `ActionContainerRunner` | `actionruntime.ContainerRunner` | shared `NewOneShotContainerRunner()` |
| `ActionLookupEnv` | `func(string) (string, bool)` | `os.LookupEnv` |
| `ActionGitHubAPIBase` | `string` | `github_pr` handler default (api.github.com) |
| `ActionHTTPClient` | `*http.Client` | handler default |
| `ActionRegisterProtected` | `func(ctx, remoteURL, branch string) error` | `nil` (no branch protection) |

`Options.SandboxEngine` / `DispatchEngine` are **never** consulted for actions.

## 2. Exact mapping

```go
want := actionruntime.ActionAddress{Type: req.Action.Type, Name: req.Action.Name, Key: req.Action.Key}

handlers := []actionruntime.Handler{
    actionruntime.NewGitPushHandler(d.opts.GitAdapter),
    actionruntime.NewGitHubPRHandler(actionruntime.GitHubPRHandlerOptions{
        Git: d.opts.GitAdapter,
        ResolveSourceCred: func(address string) (*string, *string, bool) {
            cred, ok := req.SourceCredentials[address]
            if !ok { return nil, nil, false }
            return cred.TokenRef, cred.SSHKeyRef, true
        },
        BlobStore:         d.opts.BlobStore,
        RegisterProtected: d.opts.ActionRegisterProtected,
        APIBase:           d.opts.ActionGitHubAPIBase,
        HTTPClient:        d.opts.ActionHTTPClient,
        RunID:             req.RunID,
    }),
    actionruntime.NewToolHandler(actionruntime.ToolHandlerOptions{
        Binding: func(addr actionruntime.ActionAddress) (actionruntime.ToolActionBinding, bool) {
            if addr != want { return actionruntime.ToolActionBinding{}, false }
            return actionruntime.ToolActionBinding{ToolID: req.ToolID, SandboxAddress: req.SandboxAddress}, true
        },
        Tools: func(id string) (plan.ToolSpec, bool) {
            if strings.TrimSpace(req.Tool.ID) != "" && strings.TrimSpace(id) == strings.TrimSpace(req.Tool.ID) {
                return req.Tool, true
            }
            return plan.ToolSpec{}, false
        },
        Sandboxes: func(address string) (sandboxspec.SandboxConfig, bool) {
            if address == req.SandboxAddress { return req.Sandbox, true }
            return sandboxspec.SandboxConfig{}, false
        },
        Compiler:     nil,
        HostEngine:   d.actionHostEngine(),
        Container:    d.actionContainerRunner(),
        BundleDir:    req.BundleDir,
        ImportsDir:   req.ImportsDir,
        WorkspaceDir: req.WorkspaceDir,
        SkillDirs:    req.SkillDirs,
        LookupEnv:    d.actionLookupEnv(),
        AllowHost:    d.opts.DevMode,
    }),
}

executor := actionruntime.NewExecutor(actionruntime.ExecutorOptions{
    Handlers: handlers, LookupEnv: d.actionLookupEnv(), Git: d.opts.GitAdapter,
})
```

Handlers are rebuilt per request so two concurrent actions never share closure state. Nothing in
the built handler mutates `req`.

## 3. The host-engine pitfall

`ToolHandlerOptions.HostEngine` must be a **concrete `*sandboxruntime.HostEngine`**.

The 049c handler does:

```go
concrete, ok := opts.HostEngine.(*sandboxruntime.HostEngine)
if ok {
    clone := *concrete
    clone.BaseEnv = pathHomeOnlyBaseEnv(opts.LookupEnv)
    engine = &clone
}
```

Handing it an `sandboxruntime.Engine` interface holding anything else (Podman, Dispatch, a test
double) skips that branch and the tool inherits either the daemon environment or nothing. Passing
`Options.SandboxEngine` would additionally mean a container-runtime tool silently runs on the
host. Therefore:

- `d.actionHostEngine()` returns `opts.ActionHostEngine` when non-nil, else a freshly constructed
  `NewHostEngine`.
- It must never reference `opts.SandboxEngine`.

## 4. Resolver invariants

| Resolver | Must return `false` when |
| --- | --- |
| `Binding(addr)` | `addr != want` |
| `Tools(id)` | `req.Tool.ID` empty or mismatch |
| `Sandboxes(address)` | `address != req.SandboxAddress` |
| `ResolveSourceCred(address)` | address absent from `req.SourceCredentials` |

Returning `true` with a zero value is a contract violation: 049b/049c would treat `""`/zero as a
valid binding and attempt to use it.

## 5. Request construction

```go
var timeout *time.Duration
if req.TimeoutNanos != nil { d := time.Duration(*req.TimeoutNanos); timeout = &d }
result, err := executor.Run(ctx, actionruntime.Request{
    Address: want, Type: req.Action.Type,
    Config: config, Caller: caller,
    EnvRefs: req.EnvRefs, Timeout: timeout,
    Retry: toRetryOverride(req.Retry), HasRetry: req.HasRetry,
    LookupEnv: d.actionLookupEnv(), Git: d.opts.GitAdapter,
})
```

`WorkDir` is intentionally not set: the tool handler owns `WorkspaceDir`/`BundleDir` staging, and
`git_push`/`github_pr` derive their workspace from `config.from`.

## 6. Response assembly

Encode `result.Output` via `encodeActionWireValue`. On encode failure return
`daemon: execute_action encode output: %w`. Never return `Accepted: false` with a `nil` error; the
route uses the error to drive retries.

## 7. One-shot runner invariants

- `ContainerNesting != nil` ⇒ error, no process spawned.
- `runtimeBin` = `strings.TrimSpace(req.Sandbox.Runtime)` or `podman`.
- `BuildRunArgs` only; `SessionMountLayout.HostOS = runtime.GOOS`.
- `ContainerName = "sofa-action-" + uuid.NewString()[:12]` (unique per attempt).
- `Env` sorted `KEY=VALUE`; stdin forwarded; stdout/stderr/exit code returned.
- Non-zero exit is **not** a Go error.
- Best-effort `<runtime> rm -f <name>` on cancellation / non-exit spawn failure. The cleanup call
  reuses the same `runtimeBin` and `--name` value, receives no stdin and no `-e` entries, and runs
  under a fresh uncancelled context so a cancelled parent cannot suppress it. The original
  spawn/cancellation error is returned wrapped (`errors.Is`-compatible) and the result is the zero
  `ContainerRunResult{}` — no stdout, stderr, or exit code is ever returned alongside an error, so
  a partial exit code can never be mistaken for a classified container exit.
- Never log env values or stdin.
