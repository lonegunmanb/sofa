# Feature Specification — Slice 049a: `internal/action/runtime` executor + built-in `git_push`

**Feature directory**: `specs/049a-action-executor-and-git-push/`
**Status**: Implemented by this slice
**Blueprint**: `docs/stage5/049-action-runtime-tool-and-git-github-builtins.md` §1.1, §2, §3.2, §4 (verbatim authority)
**Parent contract**: `docs/hcl-contract.md` §6 `action "<type>" "<name>"`, §7 `after = [...]`
**Upstream slice**: `specs/048a-action-spec-registry-and-decoding/` (`internal/action/spec`)
**Out of scope**: 049b `action "tool"` (`tool_handler.go`), 049c `github_pr`
(`github_client.go`, `github_pr_handler.go`), 049d daemon wiring / `!DevMode` host-sandbox
rejection.

## 1. Summary

`internal/action/spec` freezes the declaration surface only: `config {}` is never evaluated at
plan time and its `config_expr` is re-evaluated at runtime. This slice delivers the worker-side
execution half for the two simplest responsibilities:

1. An extensible `Handler` interface plus one unified `Executor` that owns dispatch, per-attempt
   timeout, retry/backoff, `error_message_regex` filtering, sensitive `env_refs` materialisation,
   and per-attempt scratch-directory lifecycle.
2. The built-in `git_push` handler that pushes a produced commit to a source branch using the
   existing `internal/git` adapter and the frozen `spec.ValidateBranchName` rules.

No DAG, schema, addressing or `golden` capability is re-implemented: the executor receives an
already caller-bound `config` object and an already-resolved `Request`.

## 2. User stories

### US1 — A worker executes one `action` chain step through a single executor

**As** a `sofa-worker` **I want** one `Executor.Run` entry point for every action type **so that**
timeout, retry, credential isolation and scratch-directory rules are implemented once and cannot
drift per action type.

**Acceptance (deterministic)**
- AC1.1 `Executor.Run` dispatches on `Request.Type` to exactly one registered handler; the
  handler sees `Request.EnvVars`, never `os.Environ`.
- AC1.2 An unregistered type fails with
  `action runtime: unknown action type "<type>" (registered: <comma list>)`.
- AC1.3 Registering the same `Type()` twice, or registering an empty `Type()`, fails
  deterministically and leaves the previous registration intact.
- AC1.4 `Types()` returns handler types in registration order.

### US2 — Operators get bounded, policy-driven retries

**As** an operator **I want** each attempt bounded by `timeout` and retried per the merged
`retry {}` policy **so that** transient host failures recover without unbounded runtime.

**Acceptance (deterministic)**
- AC2.1 Attempts are numbered `1..N` where `N = LifecycleRetries + 1`; the successful `Result`
  reports the attempt number that succeeded.
- AC2.2 The delay before retry `attempt` (0-based) is exactly
  `protocol.NextBackoff(attempt, Interval, MaxInterval)`; the executor sleeps through its
  injectable `Sleep` function.
- AC2.3 When `ErrorMessageRegex` is non-empty, an error is retried only if its message matches at
  least one compiled expression.
- AC2.4 A `PermanentError` is never retried.
- AC2.5 When `Request.Timeout` is set and positive, each attempt runs under
  `context.WithTimeout`; expiry fails with `action <address> timed out after <duration>` and does
  **not** retry.
- AC2.6 Context cancellation returns `ctx.Err()` immediately, with no sleep.
- AC2.7 Exhaustion fails with an error naming the action address and the number of attempts, and
  wrapping the last handler error.

### US3 — `git_push` publishes a produced commit to a source branch

**As** a workflow author **I want** `action "git_push" "<name>"` to publish `from.commit_sha` to
`into.url` at `ref` **so that** a run output becomes a reviewable source branch.

**Acceptance (deterministic)**
- AC3.1 `from` is required, must be a code-producing object (`kind != "source"`), and must carry a
  valid 40-character lowercase commit SHA.
- AC3.2 `into` is required, must be a `source` object with a non-empty `url`; optional
  `token_ref` / `ssh_key_ref` attributes are honoured when present.
- AC3.3 `ref` is required and is validated with `spec.ValidateBranchName` before any git call.
- AC3.4 `force_with_lease` is an optional bool defaulting to `false`. When `true`, the current
  remote head is resolved and passed as the expected old SHA; an absent remote branch yields an
  empty lease so first-time creation still works.
- AC3.5 The success output is `{ url, ref, commit_sha }` and its `cty` type is byte-identical to
  the 048a plan-time type `object({url:string, ref:string, commit_sha:string})`.
- AC3.6 No token or SSH key value ever appears in an error message or log line.

### US4 — Failed pushes and env refs recover or fail deterministically

**As** an operator **I want** observable failure modes **so that** I can distinguish a
misconfiguration from a retryable host failure.

**Observed failure / recovery cases**
- FC1. `env_refs` names a host variable that is unset or blank → immediate failure
  `action <address> env_refs["<dst>"] ("<src>") is not set or empty`; never retried because it is
  detected before the retry loop.
- FC2. A stale remote head with `force_with_lease = true` → the git CLI rejects the push and the
  remote ref is unchanged; the error is retried only if `error_message_regex` matches.
- FC3. A blocking handler exceeding `timeout` → attempt fails, no retry, no leaked scratch
  directory.
- FC4. An invalid `ref` → rejected before `PrepareWorkspace`, so the remote cannot be mutated.
- FC5. `force_with_lease = true` against a branch that does not exist yet → first push creates the
  branch successfully.

## 3. Functional requirements

- FR-001 The package is `internal/action/runtime` and depends on `internal/git`,
  `internal/provider`, `internal/protocol`, `internal/action/spec`, `internal/spec` and `cty`. It
  must not import `internal/harness/runtime`, `internal/worker/daemon`, `internal/planner` or
  `internal/applyeval`.
- FR-002 `Executor` exposes `NewExecutor(ExecutorOptions)`, `Register(Handler) error`,
  `Types() []string` and `Run(ctx, Request) (Result, error)`.
- FR-003 `Executor` guards its handler registry with a mutex; concurrent `Register`/`Types`/`Run`
  are safe.
- FR-004 `Run` materialises `EnvVars` from `EnvRefs` using the executor `LookupEnv` (default
  `os.LookupEnv`) and passes the resulting map plus a `LookupEnv` down to the handler. Handlers
  must never read `os.Environ`.
- FR-005 `Run` creates a fresh scratch directory per attempt via the injectable `TempDir`,
  assigns it to `Request.WorkDir`, and removes it before returning.
- FR-006 Retry policy resolution is `provider.MergeRetry(base, req.Retry)` when `HasRetry` is
  true, otherwise the base policy. Merge errors are surfaced, never silently ignored.
- FR-007 `IsPermanent(err) bool` and `PermanentError` are exported so future handlers can stop
  retries for non-retryable failures.
- FR-008 `NewGitPushHandler(adapter)` and `BuiltinHandlers(adapter)` are exported;
  `BuiltinHandlers` returns only `git_push` in this slice.
- FR-009 The handler uses `actionspec.TypeGitPush` (never the literal `"git_push"`) for `Type()`.
- FR-010 Config validation order is: object shape → unknown attributes → `from` → `into` → `ref`
  → `force_with_lease`. All config-value faults are prefixed `git_push config:` except the
  required-attribute errors (`git_push config requires <attr>`).
- FR-011 Execution order is `PrepareWorkspace` → optional `ResolveBranchSHA` lease resolution →
  `PushCommit`.
- FR-012 The handler never mutates the run workspace: it only writes into the executor-provided
  per-attempt scratch directory.
- FR-013 `git_push` uses the adapter injected at construction; when none was injected it falls
  back to `Request.Git`, and finally to `git.NewCLIAdapter(git.CLIAdapterOptions{})`.
- FR-014 Errors from `spec.ValidateBranchName` are wrapped while preserving the original message.

## 4. Measurable success criteria

- SC-001 `go test ./internal/action/... -count=1` passes with zero external processes in Tier 1.
- SC-002 `go test -tags=integration ./internal/action/runtime/ -run 'TestGitPush' -count=1`
  passes against real local bare repositories.
- SC-003 `gofmt -l .` prints nothing; `go build ./...`, `go vet ./...`, `go test ./... -count=1`
  are clean.
- SC-004 `git_push` output type equals
  `cty.Object(map[string]cty.Type{"url": cty.String, "ref": cty.String, "commit_sha": cty.String})`.
- SC-005 Tier 1 tests complete without sleeping: the fake `Sleep` records durations and returns
  immediately.
