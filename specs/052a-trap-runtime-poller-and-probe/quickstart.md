# Quickstart — consuming `internal/trap/runtime`

No user-facing commands exist yet; the package is consumed by 052b and 052c.

## 052c — daemon `PollTrap` endpoint and `after_chain` timeout gate

1. Build the dispatcher once per daemon (not per request) from the probe handler:
   ```go
   probe, err := trapRuntime.NewProbeHandler(trapRuntime.ProbeHandlerOptions{
       Runner: runner,            // ActionToolProbeRunner in production
       LookupEnv: d.opts.ActionLookupEnv,
   })
   dispatcher, err := trapRuntime.NewDispatcher(probe)
   ```
   In tests, `NewProbeHandler` accepts an in-memory `ProbeRunner`.

2. Resolve the trap step's `trapspec.TrapConfig` (already on the `AfterStepRecord` /
   `plan.NodeSpec`) and call:
   ```go
   outcome, err := dispatcher.Poll(ctx, trapRuntime.PollRequest{
       Address:   cfg.Address,
       TrapType:  cfg.Type,
       TrapName:  cfg.Name,
       Config:    cfg,
       Caller:    callerValue,
       ArmedAt:   step.ArmedAt,
       Now:       clock(),
       LookupEnv: scopedResolver,
   })
   ```

3. Interpret `outcome.State`:
   - `PollPass` → mark the step `SUCCEEDED` and merge the plan value with `outcome.Output`.
   - `PollRework` → call the existing 051d rework routing with `outcome.ReworkName`,
     `outcome.ReworkOn`, `outcome.Summary`.
   - `PollWaiting` → register/renew the Dapr reminder with
     `trapRuntime.PollInterval(cfg)`; release the actor lock. **Do not sleep.**
   - Any `err` → fail the step; never treat it as `WAITING`.

4. Enforce the outer timeout (052c owns this):
   ```go
   interval := trapRuntime.PollInterval(cfg)
   if trapRuntime.PollExpired(step.ArmedAt, now, cfg.Timeout) {
       err := trapRuntime.PollTimeoutError(cfg.Address, *cfg.Timeout, lastObserved)
   }
   ```
   `PollTimeoutError` wraps `ErrPollTimeout`; use `errors.Is(err,
   trapRuntime.ErrPollTimeout)` to map it to the step failure without string matching.

## 052b — `github_pr` handler

Implement `PollHandler` with `TrapType() == trapspec.TypeGitHubPR`, register it on the same
dispatcher, and reuse `PollRequest.Now`/`Caller`/`LookupEnv`, `PollOutcome.Details` for PR
metadata, and `PollState.PollPRClosed` for the closed-unmerged intervention. Probe outcomes
never emit `PR_CLOSED`, so the two handlers stay disjoint.

## Production runner wiring

```go
runner, err := trapRuntime.NewActionToolProbeRunner(trapRuntime.ActionToolProbeRunnerOptions{
    Tools:        resolveTool,
    Sandboxes:    resolveSandbox,
    Compiler:     compiler,
    HostEngine:   hostEngine,
    Container:    containerRunner,
    BundleDir:    bundleDir,
    ImportsDir:   importsDir,
    WorkspaceDir: workspaceDir,
    SkillDirs:    skillDirs,
    LookupEnv:    lookupEnv,
    AllowHost:    devMode,
})
```

`ActionToolProbeRunner` is a thin adapter over `actionruntime.NewToolHandler`; it does not
duplicate tool compilation, staging, container execution or sandbox selection.

## Testing notes for downstream slices

- Fake `ProbeRunner` for outcome/error tests; no containers or network.
- `ProbeHandlerOptions.LookupEnv` and `PollRequest.LookupEnv` both allow deterministic env
  resolution.
- `Dispatcher.Types()` is safe to read concurrently; handlers are only constructed once.
