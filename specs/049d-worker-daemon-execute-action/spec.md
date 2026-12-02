# Feature Specification — 049d `WorkerDaemon.ExecuteAction`

**Slice key**: `049d-worker-daemon-execute-action`
**Blueprint**: `docs/stage5/049-action-runtime-tool-and-git-github-builtins.md` §1.1(2–3), §2 (daemon bullet), §3.1, §3.4, §4.
**Prerequisites**: 049a `internal/action/runtime` executor/`git_push`; 049b `github_pr`/`github_client`; 049c `action "tool"` handler (all sealed, read-only here).
**Downstream consumer**: 050 `after` action chain persistence.

## 1. Problem

The action runtime (`internal/action/runtime`) can execute `git_push`, `github_pr`, and `tool`
actions in isolation, but no worker entrypoint dispatches them over Dapr. The control plane can
only start golden DAG nodes. Slice 050 needs an idempotent, epoch-scoped call that runs exactly
one action step on the owning worker and reports both the typed output and the updated
URL/branch/SHA so `AfterStepRecord` can be persisted.

This slice adds exactly that entrypoint: one Dapr service-invocation route `execute_action` on
`WorkerDaemon`, which validates ownership, enforces the `--dev` host-sandbox guard, wires the
three sealed handlers plus a production one-shot container runner, executes the action through
`actionruntime.Executor`, and maps the result to a typed wire response.

## 2. User stories

### US1 — Control plane submits one action step over Dapr
A worker actor can post an `ExecuteActionRequest` containing `RunID`, optional `HostNodeAddr`,
`Epoch`, `StepIndex`, the action address, the **already evaluated** `config`/`caller` cty values,
env **refs** (names only) and optional timeout/retry to `execute_action` and receives an
`ExecuteActionResponse` carrying the typed action output, attempt count and duration.

**Acceptance**
- `execute_action` is registered by `RegisterHandlers` alongside the existing routes.
- The response echoes `ProcessID`, `RunID`, `HostNodeAddr`, `Epoch`, `StepIndex`.
- Output round-trips through `ActionWireValue` (type JSON + value JSON).
- The daemon never evaluates HCL, DAGs, `for_each`, `depends_on`, `precondition`, or `dynamic`.

### US2 — `--dev` is enforced twice for host tools
`action "tool"` bound to `sandbox { runtime = "host" }` must be rejected before any engine or
capability is touched unless the daemon was started with `DevMode`. The 049c tool handler's
`AllowHost` gate is the second enforcement layer.

**Acceptance**
- Non-dev daemon + tool + `runtime = "host"` fails with the mandated wording, and the tool
  program is **never executed** (a marker file the program would create does not exist).
- The guard is tool-specific: a `git_push` request carrying a host sandbox object still succeeds.
- A host engine handed to the tool handler is always a concrete `*sandboxruntime.HostEngine`
  whose base env is the PATH/HOME-only resolver, never `Options.SandboxEngine`.

### US3 — `git_push` and `github_pr` dispatch through the same entrypoint
Both built-in Git/GitHub actions execute via `execute_action` with credentials carried as
**references** only.

**Acceptance**
- `git_push` prepares the pinned workspace commit and pushes the requested ref; its
  `{url, ref, commit_sha}` output matches the response's `Updated*` fields.
- `github_pr` resolves `token_ref` per source address through `ActionLookupEnv` (never from the
  wire), reuses an existing open PR instead of creating a duplicate, and returns
  `{pr_number, pr_url, head_branch, base_branch, head_sha}`.
- No credential value, env value, or stdin payload appears in the response or error text.

### US4 — Container-runtime tool actions run in one ephemeral container per attempt
`action "tool"` with a container runtime executes through `actionruntime.ContainerRunner` using a
production `OneShotContainerRunner` that delegates all CLI construction to
`sandboxruntime.BuildRunArgs`.

**Acceptance**
- Each `RunOnce` call produces a `run --rm --init` invocation with a unique `--name`, the
  bundle/imports/tools read-only mounts, `-w` working directory, and sorted `-e KEY=VALUE` entries.
- `container_nesting` is rejected before any process is spawned.
- A non-zero exit is returned as a normal `ContainerRunResult` so the tool runtime classifies it;
  only spawn failures and context cancellation are errors, and both trigger a best-effort
  `<runtime> rm -f <name>` that preserves the original error.

## 3. Deterministic acceptance criteria (test mapping)

| Criteria | Test |
| --- | --- |
| AC-1 Host tool executes in dev mode using `EnvRefs` names resolved through `ActionLookupEnv`; output decoded equals `{echo:"hello"}`; `Attempts == 1`; no error. | `TestWorkerDaemon_ExecuteActionToolHostModeUsesEnvRefs` |
| AC-2 Non-dev host tool is rejected with the action address, `runtime "host"`, and `sofa server --dev`; program never runs. | `TestWorkerDaemon_ExecuteActionRejectsHostToolSandboxWhenNotDevMode` |
| AC-3 The guard does not reject a non-tool action carrying a host sandbox. | same test, subtest `non-tool action with host sandbox is not guard-rejected` |
| AC-4 `git_push` receives the pinned SHA and pushes `feat/push`; output `{url,ref,commit_sha}`; response `Updated*` match. | `TestWorkerDaemon_ExecuteActionDispatchesGitPush` |
| AC-5 `github_pr` performs exactly one list + one create call, returns `head_sha == from.commit_sha`, non-empty `Authorization`, and no secret leak. | `TestWorkerDaemon_ExecuteActionDispatchesGitHubPR` |
| AC-6 Missing `run_id`/`action.type`/`action.name` and a foreign `process_id` produce the exact mandated errors with no executor side effects. | `TestWorkerDaemon_ExecuteActionValidationAndProcessOwnership` |
| AC-7 `ActionWireValue` round-trips scalars, numbers, lists, nested objects; marked values are unmarked; `cty.NilVal` maps to the `Unknown` sentinel. | `TestActionWireValueRoundTrip` |
| AC-8 `OneShotContainerRunner` builds ephemeral args, forwards stdin/env, returns stdout/stderr/exit code, and rejects nesting. | `TestOneShotContainerRunnerBuildsEphemeralArgs` |
| AC-8b A failed spawn or a cancelled context still triggers one best-effort `<runtime> rm -f <name>` cleanup (same runtime binary and container name, no stdin, no `-e` values, not running under the cancelled parent), preserves the original error, and returns the zero `ContainerRunResult{}` so no stdout, stderr, or exit code leaks alongside the error (the fake returns non-empty output and exit code 137 to make the assertion meaningful). | `TestOneShotContainerRunnerCleansUpAfterFailure` |
| AC-8c The production exec classifies a non-zero container exit as a normal `ContainerRunResult`, reports a spawn failure as a wrapped error, and preserves `context.Canceled`. | `TestActionContainerDefaultExecFailureClassification` |
| AC-9 A failing host tool that echoes a secret env value to stderr produces an error that does not contain that value. | `TestWorkerDaemon_ExecuteActionToolErrorRedactsEnv` |

## 4. Exact error wording

1. Missing identity:
   `daemon: execute_action requires run_id, action.type, and action.name`
2. Ownership mismatch:
   `daemon: execute_action process_id mismatch: expected %q, active %q`
3. Host sandbox without dev mode:
   `daemon: action %s: sandbox %q uses runtime %q, which is only allowed in single-node "sofa server --dev" mode`
   where `%s` is `action.<type>.<name>` (or `action.<type>.<name>["<key>"]`), `%q` is the sandbox
   address from the request, and the second `%q` is `sandboxspec.HostRuntime`.
4. Config decode: `daemon: execute_action decode config: %w`
5. Caller decode: `daemon: execute_action decode caller: %w`
6. Handler/executor errors are returned unchanged (they already begin `action <address>:` and are
   redacted by the 049c tool runtime).

## 5. 050 hand-off fields

`ExecuteActionResponse` carries `RunID`, `HostNodeAddr`, `Epoch`, `StepIndex`, and derives
`UpdatedURL`/`UpdatedBranch`/`UpdatedSHA` from the **known non-null object output only**:

| Field | First attribute | Fallback |
| --- | --- | --- |
| `UpdatedURL` | `url` | `pr_url` |
| `UpdatedBranch` | `ref` | `head_branch` |
| `UpdatedSHA` | `commit_sha` | `head_sha` |

Missing/unknown/null output leaves all three empty; the daemon never invents values. 050 persists
them into `AfterStepRecord` together with the `(RunID, HostNodeAddr, Epoch, StepIndex)` token.

## 6. Out of scope

- Any change to `internal/action/runtime`, `internal/action/spec`, `internal/sandbox`,
  `internal/git`, `internal/plan`, `internal/actor`, `internal/worker/runner`, `internal/cli`, or `web`.
- Re-implementation of `golden` HCL/DAG semantics, custom meta-attribute filtering, or retry logic
  beyond mapping `ActionRetry` → `provider.RetryOverride`.
- Tier-2 integration coverage: 049a (Git) and 049c (container/host engine) already own those
  boundaries; this slice adds Tier-1 tests only.
