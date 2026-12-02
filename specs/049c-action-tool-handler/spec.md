# Feature Specification — Slice 049c: `action "tool"` runtime handler

**Feature directory**: `specs/049c-action-tool-handler/`
**Status**: Implemented by this slice
**Blueprint**: `docs/stage5/049-action-runtime-tool-and-git-github-builtins.md` §1.2, §2, §3.1, §4
(sole behavioural authority)
**Parent contract**: `docs/hcl-contract.md` §6 `action "<type>" "<name>"` (`tool`, `sandbox`,
`env_refs`, `config {}`)
**Upstream slices**: `specs/049a-action-executor-and-git-push/` (merged `Handler` / `Request` /
`Result` / `Executor` API), `specs/048a-action-spec-registry-and-decoding/`
**Out of scope**: `BuiltinHandlers` registration, daemon `--dev` gate, resolver wiring and
`.sofaplan` execution (049d); `action "github_pr"` (049b); `action "git_push"` (049a).

## 1. Summary

`internal/action/spec` already freezes the declaration surface of `action "tool"`: the action
carries a `tool` reference, an optional `sandbox` reference, `env_refs` and a `config {}` block
whose expression is evaluated at runtime. This slice delivers the worker-side **runtime handler**
that executes one such action exactly once per attempt:

1. Resolve the plan-time tool binding (tool id + sandbox address) **by action address**, then
   resolve the `plan.ToolSpec` and `sandboxspec.SandboxConfig` through injected resolvers.
2. Marshal the evaluated `config {}` value into the tool's single JSON argument.
3. Execute the tool through `internal/tool/runtime` (`Compiler` + `Executor`), preserving its
   envelope parsing, input/output type validation, `QuotePaths` verification and `postcondition`
   evaluation.
4. Host mode (`sandbox.runtime == "host"`, `--dev` only) runs in the executor-owned per-attempt
   workspace through `sandboxruntime.Engine`; every other runtime runs exactly one fresh
   unprivileged ephemeral container per attempt through an injected `ContainerRunner`.
5. The child environment is **exactly** the materialised `action.env_refs` map — no host ambient
   environment, no repository `source` credentials, no control-plane tokens.

## 2. User stories

### US1 — Host development runs a tool without a container runtime

**As** a developer running `sofa ... --dev` **I want** `action "tool"` bound to
`sandbox { runtime = "host" }` to run the tool in the per-attempt workspace **so that** tool
actions can be exercised without Podman.

**Acceptance (deterministic)**
- AC1.1 `AllowHost == false` fails permanently with
  `action <addr>: sandbox runtime "host" requires --dev` before any compile or exec.
- AC1.2 A nil `HostEngine` fails with `action <addr>: host tool execution requires a host engine`.
- AC1.3 The tool runs in `Request.WorkDir`, never the process working directory; the engine
  receives exactly that directory.
- AC1.4 A `go_tool` is compiled and staged at `<WorkDir>/.sofa-tools/<tool-id>` with mode `0o755`;
  the dispatch command is that staged path.
- AC1.5 An `external_tool` without a bundle directory fails with
  `action <addr>: external tool "<id>" requires a bundle directory`.

### US2 — Containerized one-shot tool execution

**As** an operator **I want** every non-host `action "tool"` attempt to run in a fresh,
unprivileged, short-lived container **so that** no session, supervisor or nested engine is shared
between attempts.

**Acceptance (deterministic)**
- AC2.1 `sandbox.container_nesting != nil` fails permanently with
  `action <addr>: tool actions do not support sandbox container_nesting` without invoking the
  runner.
- AC2.2 A nil `ContainerRunner` fails with
  `action <addr>: container tool execution requires a container runner`.
- AC2.3 `go_tool` compilation targets `linux/<runtime.GOARCH>`; a compiler whose target OS is not
  `linux` is rejected permanently before compiling.
- AC2.4 The staged tools directory is `<WorkDir>/.sofa-tools`; the runnable path is the compiled
  `ContainerPath` (`/.sofa/tools/<id>`).
- AC2.5 `RunOnce` receives exactly one command, `WorkingDir == "/workspace"` for `go_tool`,
  `HostWorkspaceDir == Request.WorkDir`, the resolved `Sandbox`, and the staged
  bundle/imports/tools directories.
- AC2.6 `RunOnce` is called exactly once per attempt and is never reused across attempts.

### US3 — Credential isolation

**As** a security owner **I want** the child environment to contain only declared `env_refs`
**so that** ambient host secrets and repository credentials can never leak into an untrusted tool.

**Acceptance (deterministic)**
- AC3.1 Host mode passes exactly `Request.EnvVars` as the engine overlay; `EnvRefs` is `nil` and a
  scoped `LookupEnv` resolves only `EnvVars`.
- AC3.2 Container mode passes exactly `Request.EnvVars` as `ContainerRunRequest.Env`.
- AC3.3 `t.Setenv` ambient variables (`SOFA_TEST_HOST_SECRET`, `GITHUB_TOKEN`, source token refs)
  never appear in the child environment.
- AC3.4 An invalid env entry (`A=B`, NUL, reserved control-plane prefixes) is rejected before the
  runner is invoked.
- AC3.5 Error strings are redacted: no error may contain a value from `Request.EnvVars`.

### US4 — Typed output, envelope rejection and postconditions

**As** a workflow author **I want** rejected envelopes, postcondition violations and output-type
mismatches to fail deterministically **so that** retries never storm on a non-transient failure,
while transport/exit-code failures stay retryable.

**Acceptance (deterministic)**
- AC4.1 `config` that is empty or `cty.NilVal` is marshalled as `{}`.
- AC4.2 Non-object config fails permanently with `action <addr>: tool config must be an object`;
  unknown members fail with `action <addr>: tool config contains unknown values`; neither invokes
  the tool.
- AC4.3 `accepted == false` with `issues` yields a permanent
  `action <addr> tool "<id>" rejected input/output: <issues>` error and one executor attempt.
- AC4.4 `accepted == false` without `issues` (transport/exit-code) yields a retryable
  `action <addr> tool "<id>" failed: <handler error>` error.
- AC4.5 A `postcondition` violation is reported with the declared `error_message`.
- AC4.6 `Result.Output` is a non-null `cty.Value` whose type equals `toolSpec.OutputType`; otherwise
  a permanent `action <addr>: tool "<id>" returned invalid output type` error is returned.
- AC4.7 `Attempts` and `Duration` are never set by the handler.

## 3. Functional requirements

- FR-001 `NewToolHandler(ToolHandlerOptions) Handler` returns a handler with
  `Type() == actionspec.TypeTool`; `BuiltinHandlers` is untouched (049d registers it).
- FR-002 One handler instance serves every `action "tool"` instance in a run; all per-action data
  is resolved at execution time from `Request.Address`.
- FR-003 Resolution order: binding → tool id (non-empty) → `plan.ToolSpec` → sandbox address →
  `sandboxspec.SandboxConfig`; every failure is `Permanent`.
- FR-004 `tool_id` and the sandbox block are read from the exported plan node config
  (`planner/export.go::encodeActionConfig`); `Request.Config` carries only the evaluated tool
  input object.
- FR-005 `internal/tool/runtime` is called for compilation, envelope parsing, type validation,
  `QuotePaths` and postconditions; nothing is re-implemented.
- FR-006 `internal/sandbox/runtime` is called for host execution, argument relocation, container
  working-directory resolution and (by the 049d runner) `BuildRunArgs`.
- FR-007 Container lifecycle is the `ContainerRunner` contract: one fresh container per call,
  `--rm --init`, workspace read-write, bundle/imports/tools read-only, one command, no detach, no
  session, destroyed before returning.
- FR-008 No new module dependencies, no changes outside the allowed file list.

## 4. Success metrics

- SC-001 `go test ./internal/action/runtime/ -run ToolAction -count=1` is green.
- SC-002 `go test ./internal/action/runtime/ -run 'TestActionExecutor|TestGitPush' -count=1`
  stays green (no 049a regression).
- SC-003 `gofmt -l .` prints nothing; `go vet ./...` and `go test ./... -count=1` pass.
- SC-004 Integration test (`//go:build integration`) proves a real host-mode and a real Podman
  one-shot run with typed output and no leftover containers.
