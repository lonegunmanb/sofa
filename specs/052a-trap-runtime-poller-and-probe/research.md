# Research — 052a trap runtime poller + `probe` handler

## R1 — What does the frozen `TrapConfig` expose for `probe`?

Evidence from `internal/trap/spec/schema.go` and `internal/trap/spec/probe.go`:

- `TrapConfig.Address` (`trap.probe.<name>`), `.Type` (`"probe"`), `.Name`.
- `.Tool` — required non-blank tool id for `probe`.
- `.Sandbox` — `cty.Value`, `cty.NullVal(cty.EmptyObject)` when unset at plan time; the
  051 planner applies the `0 / 1 / >=2` default and pins a resolved sandbox at runtime.
- `.Input` — evaluated object, `cty.NullVal(cty.EmptyObject)` when unset.
- `.EnvRefs map[string]string` — destination env name → host source name.
- `.PassOn []string`, `.Reworks []ReworkConfig{Name, On, Target, MaxReworks}`.
- `.PollInterval *time.Duration` — already defaulted to `DefaultPollInterval` by
  `decodeProbeTrap`; `.Timeout *time.Duration` is the outer timeout.
- `.Clone()` deep-copies the snapshot; the handler consumes it without mutation.

Decision: consume these fields directly. No HCL re-decoding and no schema changes.

## R2 — Default interval

`trapspec.DefaultPollInterval = time.Minute`. The runtime alias
`DefaultTrapPollInterval` must equal it, and `PollInterval` still downgrades nil/≤0 to the
default because a hand-built `TrapConfig` (tests, future callers) may not have gone through
the decoder.

## R3 — Why the outer `timeout` belongs to 052c

`TrapConfig.Timeout` is the contract between 052a and 052c. The poller must be stateless per
tick: it receives `ArmedAt`, `Now` and the config, and returns one outcome. Registering a
Dapr reminder, sleeping, or failing the node on expiry requires RunActor state and the
`PersistedRunState` reminder map — that is 052c's `after_chain.go` work (blueprint §3.1).
052a therefore only exposes `PollDeadline`, `PollExpired` and `PollTimeoutError` so 052c can
implement the gate with the exact error contract, while the dispatcher itself never sleeps
or enforces a deadline.

## R4 — Reusing `actionruntime` for real tool invocation

Evidence from `internal/action/runtime/tool_handler.go`:

- `NewToolHandler(ToolHandlerOptions) Handler` and `Handler.Execute(ctx, Request)`.
- `ToolHandlerOptions.Binding func(ActionAddress) (ToolActionBinding, bool)` resolves the
  tool id and sandbox address; `Tools`, `Sandboxes`, `Compiler`, `HostEngine`, `Container`,
  `BundleDir`, `ImportsDir`, `WorkspaceDir`, `SkillDirs`, `LookupEnv`, `AllowHost` are
  forwarded verbatim.
- The handler compiles/stages `go_tool`, runs host vs one-shot container, validates env
  (reserved namespaces, git keys), redacts secrets, and validates typed output.
- `Request` carries `Config` (the tool input object), `EnvVars`, `WorkDir`; `Result.Output`
  is the validated typed output.

Decision: `ActionToolProbeRunner` builds one handler per call through
`NewToolHandler`, because `ToolHandlerOptions.Binding` is a closure over per-invocation
data. The compilers and container runner in the options are shared and stateless per call,
so per-call construction is race-free and avoids cross-contamination between concurrent
poll ticks. The handler's own `Execute` requires a non-empty `WorkDir`, hence the one temp
dir per invocation.

## R5 — Sandbox reference validation

`internal/spec/upstream_ref.go` already exports
`ValidateBlockReference(value cty.Value, expectedKind, scope string) error`, which rejects
null/missing/non-object values, missing `address`/`kind`, blank addresses, unknown values,
and wrong kinds. `internal/trap/spec` already uses it via
`workerspec.ValidateBlockReference(sandbox, "sandbox", …)`. The probe handler reuses
`corespec.ValidateBlockReference` rather than duplicating the checks.

## R6 — Env isolation semantics

`actionruntime`'s executor already materializes `env_refs` from an injected resolver and
never reads `os.Environ`; its handler re-validates reserved keys and redacts values. The
probe handler mirrors the same validation *before* invoking the runner so the runner gets a
minimal, fully controlled map, and so a missing value fails without calling the tool. The
default resolver is `os.LookupEnv`, matching the executor, but only declared source names
are ever looked up.

## R7 — Output contract

The probe tool's static output must contain `status string`, optional `summary string`,
optional `payload any`. `actionruntime` returns a typed `cty.Value`; the probe handler checks
the object shape and maps `status` to `PASS`/`REWORK`/`WAITING`. `payload` is preserved
exactly (absent → `cty.NullVal(cty.DynamicPseudoType)`). Output violations wrap
`ErrProbeOutput` and never echo payload content, so a secret mistakenly placed in `payload`
cannot reach logs through the error path.

## R8 — `poll_interval` and `Now`

`PollRequest.Now` is injected so 052c and tests can drive a deterministic clock; zero
normalizes to `time.Now()`. The handler itself does not use `Now` for probe decisions
beyond leaving it available to future handlers (`github_pr`).
