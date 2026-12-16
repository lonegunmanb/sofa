# Implementation Plan — Slice 212

## Approach

1. **Attempt-scoped execution identity**
   - Introduce an `attemptScope` helper (`g{Gen}-a{Attempt}`) in `sofa_worker_executor.go` and use it
     consistently for attempt-scoped identity validation and branch/artifact/checkpoint derivation.
   - Wrap the runner dependencies handed to `WorkerRunner` so candidate/checkpoint branch names and
     artifact Blob keys carry the attempt scope without altering legacy direct-runner defaults.

2. **Worker executor**
   - Decode `workerTaskPayload` containing the upstream `NodeExecutionRequest` fields (without
     durable functions), `Worker` config JSON, and optional resume/pause/sidecar metadata.
   - Validate `AssignedTask` identity and payload consistency.
   - Build `WorkerRunnerDeps` from the Runtime capabilities via an injectable factory for tests and
     production. Map `Runtime.Artifacts()` to a minimal `blob.Store` adapter, `Runtime.LLMProxy()`
     to the harness proxy descriptor, `PauseRequested()` to `NodeExecutionRequest.PauseRequested`,
     `Events()` to runner events, and `SecretRuntime` to Git auth when in-process.
   - Run `WorkerRunner.Run`, translate its `NodeOutcome` into a terminal `executor.Outcome`, persist
     attempt-scoped checkpoints for waiting-human / cooperative-pause / final states, and emit
     runner events.

3. **Merge executor**
   - Decode `mergeTaskPayload` with candidate/strategy/gatekeeper fields and attempt context.
   - Validate the assignment fence and derive an attempt-scoped target branch under
     `g{Gen}-a{Attempt}`.
   - Invoke `ExecuteMergeCandidate`, map success/conflict/gatekeeper failure to `executor.Outcome`,
     and persist attempt-scoped checkpoint/artifact records.

4. **Builtin and plugin wiring**
   - Add `NewSofaBuiltinExecutors(...)` registering both executors in a `BuiltinExecutor`.
   - Implement a gRPC `RuntimeService` client in `cmd/sofa-executor` (unix/tcp dialer, Describe,
     SaveCheckpoint, EmitEvent, Put/GetArtifact, AnswerDecision, WatchPause) and convert it to an
     `executor.Runtime` for the real executors. Stream heartbeats, progress, and the terminal
     outcome over `Execute`.

## Verification

- `gofmt` on changed files.
- `go test ./internal/worker/runner/...`
- `go test ./cmd/sofa-executor/...`
- `go build ./cmd/sofa-executor`
- `go run ./scripts/check-go-quality.go`

## Risks and Mitigations

- **Runtime capability gaps**: `TaskRuntime` currently returns nil for `Sessions()`/`Decisions()`.
  Use optional capability interfaces and graceful degradation rather than breaking `nib` contracts.
- **Fence enforcement**: Wrap Git and Blob operations at the executor boundary and assert isolation
  in tests using fake Git adapters.
- **Complexity gates**: Split decode/validate/run/translate into focused functions below the 80-line
  and cognitive-complexity 30 limits.

## QC Round 1 Rework Plan

- **QC-001 assignment fence**: payload carries stable submission identity (`TaskID`, `Generation`);
  `AssignedTask` supplies trusted `Attempt`/`LeaseID`; mismatch checks remain before any side effect.
- **QC-002 model credentials**: referenced `llm_proxy` model credentials fail closed unless a
  complete proxy descriptor is present; raw secrets never materialize in session provider config.
- **QC-003 sensitive payloads**: recursively reject cty sensitive marks before JSON payload encoding,
  including nested maps/lists and provider headers.
- **QC-004 human handoff**: add TaskActor `WaitForHuman` transition and runtime settlement so a
  question leaves the task in `WAITING_HUMAN` able to accept `SubmitDecision` and `ResumeTask` under
  the `(ControlVersion, DecisionID)` fence; legitimate cancellation stays terminal.
- **QC-005 assigned checkpoint**: load and verify the assigned checkpoint blob through
  `Runtime.Artifacts`, import it into the recovery path, and isolate new writes under the new attempt
  prefix.
- **QC-006 decision drain**: expose `DrainDecisions` on the runtime SPI/proto and connect it to the
  regular session interjection drains in both builtin and process modes.
- **QC-007 session bridge**: expose `RegisterSession` on the runtime SPI/proto backed by the active
  task's registry so Sidecar Ask resolves live Work/QC sessions from outside the executor.
- **QC-008 Git credential helper**: add a host-mediated `PrepareGitAuth` runtime capability and RPC
  returning only non-secret helper configuration (later generalized to the generic
  `PrepareHostHelper` capability in QC-013, with Git-specific logic moved outside `nib/**`; QC-014
  replaced the staged SSH key file with an in-memory SSH agent). The git CLI adapter consumes it via
  an `AuthEnv` hook in both worker and merge executors.
- **QC-009 cross-attempt writes**: separate read scoping (prior attempt prefixes readable) from write
  scoping (reject mismatched `g{Gen}-a{Attempt}` destinations and stale branch writes).
- **QC-010 pause bridge**: bridge accepted Pause RPC signals into the executing handler's runtime
  pause channel and order server pause so the worker saves its checkpoint under the active lease
  before TaskActor releases it; duplicate signals remain idempotent.
- **QC-011 merge ownership**: register the attempt-scoped target branch with the pinned base SHA in
  the Git ledger before creation/push.
- **QC-012 host launch**: default worker factory selects host vs container session launcher via
  `DispatchSessionLauncher` so authorized host-runtime workloads keep working.

## QC Round 2 Repair Plan

The second QC round verified QC-001 through QC-012 and left six blockers plus one summary
correction:

- **QC-013 zero-Git nib boundary**: remove Git-specific implementation and Git subprocess execution
  from `nib/worker`. Replace `GitAuthRequest`/`GitAuthSpec`/`GitAuthRuntime` and the
  `PrepareGitAuth` RPC with a generic host-credential capability. The nib host resolves only
  authorized in-memory secret references and delegates scheme-specific preparation to a helper
  injected from outside `nib`. Keep the reference-based external `sofa-executor` path through the
  generic capability.
- **QC-014 in-memory SSH secrets**: implement inline SSH private-key handling without writing the
  key to a file. Use an in-memory SSH agent exposed through a Unix socket (or equivalent host
  helper) and replace the test that required `id_key` on disk with a test asserting no resolved
  secret bytes are written under the temporary root.
- **QC-015 zero-attempt fence**: reject `AssignedTask.Attempt == 0` in the shared executor fence
  before any side effects, covering both `sofa.worker.v1` and `sofa.merge.v1`.
- **QC-016 un-restorable assigned checkpoint**: carry the assigned checkpoint sequence into
  `NodeExecutionRequest`; when nonzero, require `RecoverLatestAligned` to restore exactly that
  verified sequence instead of falling back to a fresh base workspace.
- **QC-017 pause acknowledgment ordering**: make `forwardWorkerControl` return worker pause errors
  and non-accepted responses; only call `TaskActor.PauseTask` after the worker confirms the
  checkpoint handoff. Make the worker pause endpoint return a non-success response when its wait
  context expires before execution completion. Add timeout-path regression coverage against the
  TaskActor checkpoint reducer.
- **QC-018 recoverable human handoff**: keep the active assignment parked and retry idempotent
  `WaitForHuman` calls after transient RPC failures until the actor accepts, rejects it as
  superseded, or the assignment context is canceled. Only remove/record the assignment after an
  acknowledged handoff, and prove a duplicate start does not rerun the executor.
- **QC-019 summary correction**: document the legacy `sidecar.go` observer addition and state that
  the legacy stack was retained rather than untouched.

Verification for the round includes focused runner/worker/server tests, `nibboundary`, the full
`go run ./scripts/check-go-quality.go` gate, external executor build checks, and the required
`/.sofa/artifacts/summary.md` update.

## QC Round 2 Blocker Repair Plan (QC-020–QC-024)

- **QC-020 worker pause handoff**: add a bounded pause-handoff ledger keyed by the exact assignment
  fence, track the post-pause checkpoint verdict in `TaskWorker`, require actor acceptance before
  acknowledging pause, retain failures across retries after the task exits, and suppress completion
  recording for unconfirmed handoffs. Add worker and server regressions proving a failed checkpoint
  RPC and retry do not clear the TaskActor lease or rerun the executor.
- **QC-021 explicit-version snapshot errors**: check `GetTask` errors before returning from
  `prepareControlSnapshot` even when `control_version` is explicit; keep confirmed-absent snapshot
  handling intact. Add server regressions for both failure and confirmed-absent paths.
- **QC-022 Git approval isolation**: run `git credential approve` in an isolated environment that
  strips inherited Git configuration/repository variables, disables system/global config, clears the
  credential helper list, and adds only the per-attempt memory cache. Verify with real Git and
  synthetic tokens that global, parameter, and repository persistent helpers never store the token.
- **QC-023 proxy lifetime during cooperative pause**: stop revoking the attempt proxy in the pause
  handler; close/revoke it on task exit while preserving immediate abort and fencing revocation.
  Add an end-to-end proxy-backed pause-between-turns regression.
- **QC-024 same-version pause replay**: treat a same-generation, same-version `PAUSING`/`PAUSED`
  pause as an idempotent replay that skips worker signaling and delegates to the TaskActor, while
  retaining stale active-control rejection. Cover both `PAUSING` and `PAUSED` replays and stale
  active control in server tests.

Verification for this rework includes focused worker/server/Git helper tests, race tests for the
affected packages, `go run ./scripts/check-go-quality.go`, `go build ./cmd/sofa-executor ./cmd/nib`,
`nibboundary`, and formal/chaos tagged compilation.
