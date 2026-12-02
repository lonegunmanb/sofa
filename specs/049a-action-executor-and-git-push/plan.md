# Implementation Plan — Slice 049a

**Feature**: `specs/049a-action-executor-and-git-push/`
**Blueprint authority**: `docs/stage5/049-action-runtime-tool-and-git-github-builtins.md` §1.1, §2, §3.2, §4

## 1. Package / file layout

```
internal/action/runtime/
  executor.go                          # ActionAddress, Request, Result, Handler, Executor,
                                       #   PermanentError/IsPermanent, env materialiser
  git_push_handler.go                  # NewGitPushHandler, BuiltinHandlers, config decoder
  executor_test.go                     # Tier 1: dispatch/retry/timeout/env/scratch + fake git
  git_push_handler_integration_test.go # Tier 2 (`//go:build integration`): real bare repos
specs/049a-action-executor-and-git-push/
  spec.md data-model.md plan.md quickstart.md tasks.md
  contracts/action-runtime.md contracts/git-push-action.md
```

Deliberately absent (owned by later slices): `tool_handler.go` (049b), `github_client.go` /
`github_pr_handler.go` (049c), `internal/worker/daemon` wiring and the `!DevMode` host-sandbox
rejection (049d). `internal/action/spec` is consumed read-only.

## 2. Executor pipeline

```
Run(ctx, Request)
  ├─ dispatch: e.handlers[req.Type]  ── miss → "unknown action type %q (registered: ...)"
  ├─ env materialisation: EnvRefs → EnvVars (fail fast, outside the retry loop)
  ├─ policy: base policy  ── req.HasRetry → provider.MergeRetry(base, req.Retry)
  └─ for attempt := 0 .. policy.LifecycleRetries
       ├─ ctx.Err() → return ctx.Err()
       ├─ attemptCtx := ctx | context.WithTimeout(ctx, *req.Timeout)
       ├─ workDir := TempDir(); req.WorkDir = workDir
       ├─ handler.Execute(attemptCtx, req)
       ├─ cleanup: cancel(); os.RemoveAll(workDir)
       └─ success → Result{Output, Attempts: attempt+1, Duration: since(start)}
          failure → stop on timeout / ctx done / permanent / last attempt /
                    error_message_regex miss; else
                    Sleep(ctx, protocol.NextBackoff(attempt, Interval, MaxInterval))
```

`Executor.Register` rejects empty and duplicate `Type()` values. Registration order is preserved
for `Types()`. `NewExecutor` keeps the first option-handler registration failure and reports it
from `Run`, so construction cannot panic while mis-wiring stays observable.

## 3. Reuse map (no re-implementation)

| Need | Reused from |
| --- | --- |
| Remote fetch / push / lease | `git.Adapter` (`PrepareWorkspace`, `ResolveBranchSHA`, `PushCommit`) |
| Auth env wiring | `git.AuthConfig{TokenRef, SSHKeyRef}` + `git.NewCLIAdapter` |
| Commit SHA validity | `git.IsValidCommitSHA` |
| Branch-name rules | `spec.ValidateBranchName` |
| Action type constant | `actionspec.TypeGitPush` |
| Env-ref isolation style | mirrors `internal/harness/runtime.MaterializeHarnessEnv` wording, re-implemented locally to avoid inverting layering |
| Retry policy merge | `provider.RetryOverride`, `provider.MergeRetry`, `provider.DefaultRetryPolicy` |
| Backoff schedule | `protocol.NextBackoff` |
| Value modelling | `cty.ObjectVal`, `cty.Object(map[string]cty.Type{...})` |

## 4. Golden isomorphism

Nothing in this slice touches HCL decoding, block registration, meta-arguments, DAG construction
or plan/apply traversal. `Executor` consumes the plan-time `ActionConfig` snapshot produced by
`internal/action/spec` and the runtime-evaluated `config` object that 050 will bind with the real
`caller` value. No custom `for_each`/`depends_on`/`precondition`/`dynamic` handling exists here.

## 5. Constitution Check (Principles I–VI)

| Principle | Assessment |
| --- | --- |
| **I. Spec-first, single-purpose slices** | ✅ One slice = one executor + one built-in handler; 049b/049c/049d are explicitly excluded. Spec/plan/data-model/contracts/tasks authored before production code. |
| **II. Frozen contracts are authoritative** | ✅ `git_push` output type, config attributes and diagnostics follow `docs/hcl-contract.md` §6 verbatim; plan-time type comes from 048a's `newActionValue`. |
| **III. Pure core & real-dependency boundaries** | ✅ `internal/action/runtime` has no `os/exec`, no Dapr, no HTTP; git I/O only through the injected `git.Adapter`. Tier 1 tests are deterministic and spawn no processes; real git lives behind `//go:build integration`. |
| **IV. Mandatory TDD** | ✅ Every test task precedes its implementation task in `tasks.md`; Red→Green evidence recorded. |
| **V. Surgical, no scope creep** | ✅ Exactly two production files, two test files and the spec directory. No edits to `internal/action/spec`, schemas, planner, applyeval, daemon or `web/`. |
| **VI. Research-first & anti-monolith** | ✅ Investigated `git.Adapter`/`CLIAdapter`, `provider.MergeRetry`, `protocol.NextBackoff`, `spec.ValidateBranchName`, `MaterializeHarnessEnv`, and 048a code before sizing; no oversized bundling (tool/github_pr/daemon deferred). |

## 6. Complexity Tracking

| Deviation | Why | Principle |
| --- | --- | --- |
| Real bare-repo `git_push` assertions live in `git_push_handler_integration_test.go` behind `//go:build integration`, not in the literal `executor_test.go` named by the slice brief | `executor_test.go` must stay Tier 1: fast, deterministic, zero external processes. Real `git init --bare`/`git push` spawns the git CLI, which Principle III and AGENTS.md §4 restrict to Tier 2. `executor_test.go` still covers `git_push` against a recording fake `git.Adapter` for the exact call sequence, lease SHA and validation ordering. | III |

## 7. Test strategy summary

- **Tier 1** — `executor_test.go`: scripted fake handler, recording fake `git.Adapter`, fake
  `Sleep`, fake `TempDir`. Asserts exact diagnostics, attempt counts, backoff durations, env
  isolation, scratch-dir cleanup and git call ordering.
- **Tier 2** — `git_push_handler_integration_test.go`: real `git` binary, `t.TempDir()` only, no
  network. Bare repo as `into.url`; seeded source repo; asserts pushed SHA, lease update, stale
  lease rejection with an unchanged ref, and pre-mutation rejection of an invalid `ref`.
