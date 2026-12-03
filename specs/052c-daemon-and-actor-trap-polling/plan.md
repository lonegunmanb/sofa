# Implementation plan — Slice 052c

## Approach

Six surgical workstreams. Nothing in `internal/trap/runtime` or `internal/trap/spec` changes:
052c only *constructs* handlers/configs and *maps* `PollOutcome` onto actor state.

### Workstream A — `internal/applyeval/after.go` (additive config evaluation)

```go
type PollTrapEvalInput struct {
	Planned      plan.NodeSpec
	Step         AfterStepSpec
	Caller       CallerState
	Predecessors []AfterStepOutput
}

func EvalPollTrapConfig(ctx *hcl.EvalContext, in PollTrapEvalInput) (trapspec.TrapConfig, error)
```

- Reuses `newAfterStepContext` + `evalAfterExpression`; no new evaluation machinery.
- Evaluates `input_expr`, `source_expr`, `pr_number_expr` and copies the `_raw`/`bind_sha_expr`
  variants.
- Copies statics by the authoritative export keys (`tool`, `sandbox`, `env_refs`, `pass_on`,
  `reworks`, `poll_interval_nanoseconds`, `timeout_nanoseconds`, `checks_fail_fast`, `options`,
  `artifacts`, `name`, `type`, `address`).
- `evalTrapStep` is untouched; a regression test pins `trap.<type>.<name>` output shape.
- Imports neither `internal/worker/daemon` nor `internal/actor/run` (no cycles).

### Workstream B — `internal/worker/daemon/daemon.go` (`poll_trap`)

- `PollTrapRequest` / `PollTrapResponse` wire types (see
  `contracts/poll-trap-endpoint.md`).
- Route `"poll_trap"` in `RegisterHandlers` → `d.pollTrapHandler`.
- `(*WorkerDaemon).PollTrap` validates in the documented order (reusing the `ExecuteAction`
  ownership wording and host-sandbox wording), decodes `ActionWireValue`s, builds
  `trapspec.TrapConfig` from the request only, then calls `Dispatcher.Poll` **once**.
- Probe execution wraps `runtime.NewActionToolProbeRunner` (frozen `052b`, lines 663-793) with
  `AllowHost: d.opts.DevMode`, `d.actionHostEngine()`, `d.actionContainerRunner()`,
  `d.actionLookupEnv()` and the request dirs — one tool invocation per `Invoke`, zero slots.
- GitHub options read `d.opts.ActionGitHubAPIBase` / `d.opts.ActionHTTPClient` (there is no
  `actionGitHubOptions()` helper) plus `d.actionLookupEnv()` and a `ResolveSourceCred` derived
  from `req.SourceCredentials`.
- Errors return `(PollTrapResponse{}, err)`; never a fabricated `WAITING`.

### Workstream C — `internal/actor/run/types.go` (persistence + seams)

- `AfterStepRecord`: `ArmedAt`, `PollInterval`, `PollLastAt`, `PollInFlight`, `PollStartedAt`,
  `PollReminderName`, `ExpectedHeadSHA`, `LastObserved`, `LastReworkSHA`.
- `persistedRunState.TrapPollReminders map[string]time.Time` (lazy init).
- `ReminderScheduler.EnsurePeriodicStepReminder(...)` + Dapr impl (`Period` set).
- `WorkerActionDispatcher.PollTrap(...)` + Dapr impl on route `poll_trap`.
- `mirrorAfterSteps` mirrors the new fields.

### Workstream D — `internal/actor/node/types.go`

Exactly one added constant: `DecisionKindTrapPRClosed DecisionCardKind = "trap_pr_closed"`.

### Workstream E — `internal/actor/run/after_chain.go`

- Replace the `unsupported until slice 052` branch in `suspendOnTrapStepLocked`.
- New `trapPollAction`, `dispatchTrapPoll`, `applyTrapPollResultLocked`,
  `trapPollTimeoutLocked`, `trapPollReminderName`, `isTrapPollReminderName`.
- Extend `applyTrapSuspensionActions` to register the periodic reminder and `go` the poll
  dispatch outside the lock.
- `PASS` adopts `UpdatedURL/Branch/SHA` via the existing `applyFinalAfterStepOutcome`.

### Workstream F — `internal/actor/run/run_actor.go`

- `ReminderCall` accepts poll reminders with the terminal/paused short-circuit.
- Poll-outcome application: `WAITING` / `PASS` / `REWORK` / `PR_CLOSED`.
- Extract `routeTrapReworkLocked` from `applyTrapAnswerLocked` (behavior of `051` preserved).
- `SubmitTrapDecision` branches on `DecisionKindTrapPRClosed`.
- Cold-start healing.

## Order of work (TDD)

1. Author spec artifacts (this directory).
2. RED tests: `internal/applyeval/after_test.go`, `internal/worker/daemon/daemon_test.go`,
   `internal/actor/run/run_actor_test.go` (+ fakes). Run, record expected failures.
3. GREEN: A → D → C → B → E → F (types before users).
4. Refactor while green.
5. Gates: `gofmt -l .`, `go vet ./...`, targeted `go test`, full `go test ./... -count=1`.

## Constitution Check

**I. Spec-First Delivery** — This slice is delivered spec-first: `spec.md`, `plan.md`,
`research.md`, `data-model.md`, `contracts/*`, `quickstart.md` and `tasks.md` are authored and
approved before any production code, and every requirement is traceable to FR/SC ids.

**II. Strict TDD** — RED tests are written first for every workstream and their expected
failure reasons recorded in `tasks.md`; GREEN is the minimal implementation; refactor keeps
them green. No test task is optional.

**III. Pure Core & Real-Dependency Boundaries** — The new pure logic
(`EvalPollTrapConfig`) lives in `internal/applyeval` with no `os/exec`/container/Dapr coupling.
The daemon adapter is the only place that touches containers/HTTP and it is exercised by
existing `httptest`/fake-tool harnesses (Tier 1) plus the existing Tier 2 hooks; no mocking of
Git CLI output.

**IV. Runtime Enforcement Over Prompt Trust** — All gating is in Go: host-sandbox rejection in
both the actor and the daemon, epoch/step/SHA/in-flight fencing before any mutation, timeout
enforcement from persisted `ArmedAt`, and `max_reworks` budget accounting kept in the extracted
routing helper. No prompt enforces any of it.

**V. Single-Node & Distributed Parity** — `poll_trap` is a normal Dapr service-invocation route
on the existing worker daemon, so single-node and multi-worker deployments use the same code
path; the host-sandbox escape hatch is gated by `DevMode` exactly like `ExecuteAction`.

**VI. Research-First & Surgical Task Sizing** — `research.md` R1-R11 cite file/line evidence
for every design decision; the slice is one cohesive, independently testable unit (one
endpoint + one state machine) with no unrelated HCL block family or subsystem bundled in.

## Complexity Tracking

| # | Deviation | Why needed | Why it is minimal |
|---|-----------|-----------|-------------------|
| (a) | One new exported `applyeval` helper | `evalTrapStep` publishes only `{address,kind,type,name}` and that value is a public contract used by `after`/`upstream` traversals, so the arm-time config cannot be read from it | Single function reusing existing `newAfterStepContext`/`evalAfterExpression`; zero new evaluation machinery, no import cycles |
| (b) | New `AfterStepRecord` + `persistedRunState` fields | Poll cadence, timeout origin, fencing token and last observation must survive cold start and rework | All fields optional/`omitempty`; new map initialized lazily so pre-052c state still decodes; mirrored through the existing `mirrorAfterSteps` path |
| (c) | One new `ReminderScheduler` method | Polling needs a repeating reminder; `EnsureStepReminder` is one-shot and is still used by trap timers | Additive method; existing method untouched; one Dapr `RegisterActorReminder` call with `Period` set |
| (d) | One additive `node` constant | `PR_CLOSED` needs a distinct card kind so `053` and `SubmitTrapDecision` can branch without overloading `trap_human` | Exactly one constant; no NodeActor behavior change, no `RaiseTrapDecisionReq` change |