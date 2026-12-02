# Research — 049d `WorkerDaemon.ExecuteAction`

Four decisions were required. Each is backed by evidence read from the sealed 049a/b/c sources
and the existing daemon.

## D1 — Register the three handlers explicitly in the daemon, not through `BuiltinHandlers`

**Decision.** `ExecuteAction` builds its own `[]actionruntime.Handler` containing
`NewGitPushHandler`, `NewGitHubPRHandler`, and `NewToolHandler`.

**Evidence.**
- `internal/action/runtime/executor.go` `BuiltinHandlers(adapter)` returns only `git_push`.
- `internal/action/runtime/executor_test.go::TestBuiltinHandlersRegistersOnlyGitPush` pins
  `len(handlers) == 1`, so extending it would break a sealed 049a test.
- `github_pr` and `tool` need per-request options (`ResolveSourceCred`, `RunID`, `BlobStore`,
  `RegisterProtected`, `Binding`, `Tools`, `Sandboxes`, `HostEngine`, `Container`, dirs,
  `AllowHost`) that a shared package-level constructor cannot express.

**Consequence.** `BuiltinHandlers` and its test are untouched; the daemon owns the wiring, and
the 049c "wiring obligations" are satisfied purely inside `daemon.go`.

## D2 — Local cty wire DTOs, because `internal/actor/run` imports this package

**Decision.** Define `ActionWireValue` (and the surrounding request/response DTOs) in
`package daemon` instead of reusing the run actor's `WireValue`.

**Evidence.**
- `internal/actor/run/types.go` (line 21) and `internal/actor/run/run_actor.go` (line 42) import
  `github.com/lonegunmanb/sofa/internal/worker/daemon`.
- Importing `internal/actor/run` from the daemon would therefore create an import cycle that the
  Go toolchain rejects.
- The run actor's `WireValue` codec also depends on actor-side concerns (marks/checkpointing) that
  the daemon must not couple to.

**Consequence.** `ActionWireValue` duplicates ~20 lines of `ctyjson` plumbing and is documented as
intentionally local. Encoding always calls `UnmarkDeep()` first, so marked values never hit JSON.

## D3 — `HostEngine` must be a concrete `*sandboxruntime.HostEngine`

**Decision.** `Options.ActionHostEngine` is typed `*sandboxruntime.HostEngine`, and
`d.actionHostEngine()` constructs `sandboxruntime.NewHostEngine(...)` when unset. It never falls
back to `Options.SandboxEngine` or `DispatchEngine`.

**Evidence.**
- `internal/action/runtime/tool_handler.go` activates host isolation only when `HostEngine`
  type-asserts to `*sandboxruntime.HostEngine`; only then does it clone the engine and replace
  `BaseEnv` with a PATH/HOME-only resolver derived from `LookupEnv`.
- `internal/action/runtime/tool_handler_test.go::TestToolActionHostEnvIsolation` proves the
  isolation contract: with `os.Environ()` as the base, the child still sees only `PATH=/usr/bin`.
- Passing a container/dispatch engine would either fail the assertion (silently losing `--dev`
  gating) or leak the ambient process environment into a host tool.

**Consequence.** Host tools always run with the sanitized base env regardless of daemon env.

## D4 — Reuse `sandboxruntime.BuildRunArgs` for one-shot containers

**Decision.** `OneShotContainerRunner.RunOnce` builds a `sandboxruntime.SessionMountLayout` and
calls `sandboxruntime.BuildRunArgs`; it never hand-assembles `run`/`-v`/`-e` flags.

**Evidence.**
- `internal/sandbox/runtime/spec.go` `BuildRunArgs` already emits `run --rm --init -w <workdir>
  --network <net> -e HOME=/tmp/sofa-home`, the bundle/imports/tools read-only mounts, workspace
  mounts, and optional `--name`/`--entrypoint`, in the order container runtimes accept.
- `internal/harness/runtime/container_runner.go` uses the same helper, so flag drift would be a
  single-point fix rather than two divergent implementations.
- `ResolveContainerWorkDir` enforces the `/workspace` prefix rule, which `BuildRunArgs` assumes.

**Consequence.** New container semantics are inherited automatically; the daemon adds only
`--name` uniqueness, sorted `-e` entries, stdin forwarding, exit-code classification, and
best-effort cleanup.

## Alternatives rejected

| Alternative | Why rejected |
| --- | --- |
| Extend `BuiltinHandlers` to all three handlers | Breaks sealed 049a test and cannot express per-request options. |
| Reuse `actor/run.WireValue` | Import cycle (`actor/run` → `daemon`). |
| Pass `Options.SandboxEngine` as `HostEngine` | Silently bypasses 049c host env isolation. |
| Hand-roll container CLI args | Duplicates `BuildRunArgs`, violates the anti-monolith rule. |
| Decode HCL/config in the daemon | `Config` arrives evaluated; decoding would re-implement `golden`. |
