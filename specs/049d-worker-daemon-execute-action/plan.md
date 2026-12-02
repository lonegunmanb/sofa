# Implementation Plan — 049d `WorkerDaemon.ExecuteAction`

## 1. File layout (only these files change)

| File | Change |
| --- | --- |
| `internal/worker/daemon/daemon.go` | New `Options` fields, wire DTOs, `ExecuteAction`, `handleExecuteActionInvocation`, `execute_action` route, cty helpers, retry mapping, resolver accessors, `OneShotContainerRunner` |
| `internal/worker/daemon/daemon_test.go` | T001–T008 + `fakeActionGitAdapter` |
| `specs/049d-worker-daemon-execute-action/**` | This spec set |

No new production package, no new test package, no Tier-2 suite.

## 2. Pipeline

```
Dapr service invocation "execute_action"
        │
        ├─ decode ExecuteActionRequest (JSON)
        ├─ 1. validate run_id / action.type / action.name
        ├─ 2. process ownership (d.mu → processID)
        ├─ 3. tool + host sandbox + !DevMode ⇒ reject before any engine
        ├─ 4. decode Config (⇒ EmptyObjectVal when absent), decode Caller (⇒ NilVal)
        ├─ 5. build per-request handlers
        │      git_push   : NewGitPushHandler(d.opts.GitAdapter)
        │      github_pr  : NewGitHubPRHandler({ResolveSourceCred, RunID, BlobStore, ...})
        │      tool       : NewToolHandler({Binding, Tools, Sandboxes, HostEngine, Container, AllowHost})
        ├─ 6. executor.Run(ctx, actionruntime.Request{...})
        └─ 7. encode Output + derive UpdatedURL/Branch/SHA → ExecuteActionResponse
```

## 3. Reuse map

| Need | Reused symbol | Never re-implement |
| --- | --- | --- |
| cty ↔ JSON | `cty.UnmarkDeep`, `ctyjson.MarshalType/Marshal/UnmarshalType/Unmarshal` | a second codec |
| Retry mapping | `provider.RetryOverride` | retry loops |
| Git push | `actionruntime.NewGitPushHandler` | git plumbing |
| GitHub PR | `actionruntime.NewGitHubPRHandler` + `ResolveSourceCred` | HTTP PR logic |
| Tool execution | `actionruntime.NewToolHandler`, `toolruntime` | tool env/redaction logic |
| Host env isolation | `*sandboxruntime.HostEngine` clone inside the handler | ambient env filtering |
| Container args | `sandboxruntime.SessionMountLayout` + `BuildRunArgs` | CLI flag assembly |
| Address formatting | `actionruntime.ActionAddress.String()` | local string building |

## 4. Constitution Check

| Principle | Compliance |
| --- | --- |
| I — Spec-first, no code without spec | `specs/049d-*` authored before production code; all tasks tracked in `tasks.md`. |
| II — Anti-monolith, minimal independently testable slice | Single daemon entrypoint; no actor/planner/CLI/web edits; 6 new `Options` fields. |
| III — Do not re-implement `golden` / sealed subsystems | No HCL, DAG, `for_each`, `depends_on`, `precondition`, or `dynamic` handling; `Config`/`Caller` arrive evaluated; 049a/b/c untouched. |
| IV — Mandatory TDD, Tier 1 vs Tier 2 | Red→Green→Refactor; 9 Tier-1 tests in `package daemon_test`; no external processes/network in Tier 1 (host tool test uses `/bin/sh`, container runner test uses a fake `Exec`). |
| V — Runtime safety invariants | Host tools gated twice (`DevMode` guard + `AllowHost`); concrete `*HostEngine` only; epoch/step token echoed for 050 fencing; secrets never on the wire or in errors. |
| VI — Operational hygiene | `gofmt`, `go vet ./...`, targeted + full `go test ./...`, and integration run all recorded below. |

## 5. Verification gates

| # | Command | Expected |
| --- | --- | --- |
| 1 | `gofmt -l .` | empty |
| 2 | `go vet ./...` | clean |
| 3 | `go test ./internal/worker/daemon/ -run 'TestWorkerDaemon_ExecuteAction\|TestActionWireValue\|TestOneShotContainerRunner\|TestActionContainerDefaultExec' -count=1` | pass |
| 4 | `go test ./internal/action/runtime/ -count=1` | pass (no 049a/b/c regression) |
| 5 | `go test ./... -count=1` | pass |
| 6 | `go test -tags integration ./internal/action/runtime/... -count=1` | pass/skip recorded |

### 5.1 Recorded results

| # | Command | Result (verbatim) |
| --- | --- | --- |
| 1 | `gofmt -l .` | no output |
| 2 | `go vet ./...` | no output (clean) |
| 3 | `go test ./internal/worker/daemon/ -run 'TestWorkerDaemon_ExecuteAction\|TestActionWireValue\|TestOneShotContainerRunner\|TestActionContainerDefaultExec' -count=1` | `ok github.com/lonegunmanb/sofa/internal/worker/daemon 0.020s` |
| 4 | `go test ./internal/action/runtime/ -count=1` | `ok github.com/lonegunmanb/sofa/internal/action/runtime 0.103s` |
| 5 | `go test ./... -count=1` | all packages `ok`; no failures |
| 6 | `go test -tags integration ./internal/action/runtime/... -count=1` | `ok github.com/lonegunmanb/sofa/internal/action/runtime 0.568s` |

Targeted test detail (#3, `-v`):

```
--- PASS: TestWorkerDaemon_ExecuteActionToolHostModeUsesEnvRefs (0.00s)
--- PASS: TestWorkerDaemon_ExecuteActionRejectsHostToolSandboxWhenNotDevMode (0.00s)
--- PASS: TestWorkerDaemon_ExecuteActionDispatchesGitPush (0.00s)
--- PASS: TestWorkerDaemon_ExecuteActionDispatchesGitHubPR (0.00s)
--- PASS: TestWorkerDaemon_ExecuteActionValidationAndProcessOwnership (0.00s)
--- PASS: TestActionWireValueRoundTrip (0.00s)
--- PASS: TestOneShotContainerRunnerBuildsEphemeralArgs (0.00s)
--- PASS: TestOneShotContainerRunnerCleansUpAfterFailure (0.00s)
    --- PASS: TestOneShotContainerRunnerCleansUpAfterFailure/spawn_failure (0.00s)
    --- PASS: TestOneShotContainerRunnerCleansUpAfterFailure/context_cancellation (0.00s)
--- PASS: TestActionContainerDefaultExecFailureClassification (0.00s)
--- PASS: TestWorkerDaemon_ExecuteActionToolErrorRedactsEnv (0.00s)
ok  github.com/lonegunmanb/sofa/internal/worker/daemon  0.020s
```

Integration skip recorded (#6, `-v`):

```
=== RUN   TestToolActionIntegrationContainerGoTool
    action_integration_test.go:312: podman is not installed
--- SKIP: TestToolActionIntegrationContainerGoTool (0.00s)
```

All other `-tags integration` tests in the tree passed, including
`TestToolActionHostEnvIsolation`, `TestToolActionContainerEnvIsolation`,
`TestToolActionHostGuards`, `TestToolActionContainerGuards`,
`TestToolActionNeverLeaksEnvValues`, and `TestToolActionPostconditionViolation`. The pre-existing
`TestBuiltinHandlersRegistersOnlyGitPush` in `go test ./internal/action/runtime/` remains green,
confirming `BuiltinHandlers` was not touched.

### 5.2 Tier-2 note

No new Tier-2 suite is added. The real Git boundary is already exercised by 049a's
`internal/action/runtime` integration tests, and the container/host-engine boundary by 049c's.
Duplicating them at the daemon layer would test the same adapters through a thicker seam with no
new coverage. Tier-1 daemon tests use a fake `git.Adapter`, a fake `ActionContainerExecFunc`, a
temporary shell script as the container-runtime binary (to exercise the production exec's
classification), and a real `/bin/sh` host process only (no network, no container runtime).

Skipped commands: none intentionally skipped; if the integration build tag run reports skips
(missing `podman`/`git`), they are recorded verbatim in the results table.

## 6. Complexity Tracking

Empty — no justified violations. The only visible duplication (local `ActionWireValue` codec and
`toRetryOverride`) is mandated by the `actor/run → daemon` import cycle and by avoiding edits to
sealed 049a sources.

## 7. Results

| Gate | Result |
| --- | --- |
| `gofmt -l .` | `(no output)` |
| `go vet ./...` | clean |
| targeted daemon tests | 9 tests + subtests pass |
| `go test ./internal/action/runtime/ -count=1` | pass (incl. `TestBuiltinHandlersRegistersOnlyGitPush`) |
| `go test ./... -count=1` | pass |
| `go test -tags integration ./internal/action/runtime/... -count=1` | recorded in `/.sofa/artifacts/summary.md` |
