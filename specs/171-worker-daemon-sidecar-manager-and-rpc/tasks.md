# Tasks — Slice 171: Worker daemon SidecarManager and Dapr sidecar RPCs

Blueprint: `docs/stage11/171-worker-daemon-sidecar-manager-and-rpc.md`
Design: `docs/stage11/sidecar-ask-native-fork-design.md` (D3, D4, D5, D8)
Package under change: `internal/worker/daemon` only (plus `specs/`).

Red → Green → Refactor. Every implementation task is preceded by the failing test that
justifies it. No task touches `plugins/**`, `internal/actor/**`, `internal/server/**`,
`internal/cli/**`, `internal/mcpserver/**`, `web/**`, or `NodeContainerSpec`.

## Phase 1 — Evidence & specification

- [x] **T001** Record the upstream evidence for the slice: `runner.LiveSessionRegistry` /
      `LiveSessionRecord` (`Resolve`/`ActiveRole`/`ErrSidecarSessionNotFound`/
      `ErrSidecarUnsupported`), `runner.SidecarExecutor.Open` + `runner.SidecarSession`
      (`ID`/`Session`/`Close`), `harnessruntime.Session.RunTurn` signature, `redact.Redactor`
      (`ScrubStreamChunk`/`Scrub`/`MaxPatternLen`/`Placeholder`), `daemon.Options.PubSub` +
      `PubSubPublisher`, `nodeTaskKey`, and the existing `InvokeMethodWithContent` call shape.
      Captured in `plan.md` §Phase 0.
- [x] **T002** Write `spec.md` (5 user stories, FR-001..FR-007, SC-001..SC-003).
- [x] **T003** Write `plan.md` (constants/DTO surface, claim/`opMu` protocol, streaming
      redaction plan, daemon wiring points, verification commands).

## Phase 2 — Red (failing tests first)

All tests live in `internal/worker/daemon/sidecar_manager_test.go` (package `daemon_test`)
and drive only exported surface plus the existing Dapr fakes.

- [x] **T010** `TestSidecarManagerReusesOneForkSessionAcrossTurns` — two sequential `Ask`
      calls on the same running node open exactly one sidecar session, mint distinct
      `sturn-` turn ids, resolve `source_role`/`source_session_id` from the registry, and
      report both turns through `Get`.
- [x] **T011** `TestSidecarManagerRejectsSameRoleReaskAndPreemptsOnResetOrRoleSwitch` —
      a same-role re-ask while busy returns `ErrSidecarBusy` / `SIDECAR_BUSY` without
      touching the in-flight turn; `reset: true` and an explicit other role each preempt
      (old turn cancelled, old session closed once, `sidecar.session_closed` published, a
      new session opened); `Reset` closes and a second `Reset` is a no-op.
- [x] **T012** `TestSidecarManagerSerializesConcurrentPreemptions` — two concurrent
      resetting asks never have two container handshakes in flight (fake opener tracks max
      concurrency == 1), exactly one ask wins, and the preempted ask receives a typed
      `SIDECAR_BUSY` rejection instead of an unclassified error.
- [x] **T013** `TestSidecarManagerTurnTimeoutMarksFailedAndReleasesSlot` — the turn deadline
      fails the record, publishes `sidecar.turn_failed`, and leaves the slot claimable by a
      same-role follow-up.
- [x] **T014** `TestSidecarManagerIdleTimeoutClosesSession` — the idle timer closes the
      session, publishes `sidecar.session_closed`, and clears `Active`.
- [x] **T015** `TestSidecarManagerCleanupPathsCloseEverySidecar` — `CleanupNode`,
      `CleanupAll` and repeated cleanup close each session exactly once; unknown node
      semantics are `NODE_NOT_RUNNING` / `{Running:false}` / `{Closed:false}`.
- [x] **T016** `TestSidecarManagerStreamsRedactedDeltasOnDedicatedTopic` — a secret split
      across many tiny chunks never reaches the wire in cleartext, the concatenated
      `sidecar.delta` text equals the fully scrubbed answer, `sidecar.turn_completed.text`
      carries the whole scrubbed answer, and every record is published to
      `sofa.node.sidecar` (never `sofa-events`).
- [x] **T017** `TestSidecarRPCsExposeEnvelopeErrorsAndLifecycle` — the three Dapr routes
      return `error_code`/`error` envelopes with a nil Go error for business failures and
      the full lifecycle DTOs for success.
- [x] **T018** `TestSidecarClientSurfacesBusinessErrors` — the Dapr client wrapper returns
      transport errors untouched and decodes `error_code` into `*SidecarRPCError`.
- [x] **T019** `TestNodeTaskPublishesLiveSessionsAndCleansSidecarOnAbort` — `runNodeTask`
      hands a non-nil `LiveSessions` registry to the executor, registers the slot with the
      manager, and closes the sidecar session when the node is aborted.
- [x] **T019a** `TestSidecarManagerPassesFencedPromptToForkedSession` — a non-empty
      `LLMQuestion` is the prompt handed to `RunTurn` while `SidecarTurnRecord.Question`
      keeps the scrubbed operator question.
- [x] **T019b** `TestSidecarManagerRejectsUnregisteredRoleWithSessionNotFound` — asking for
      a role that never opened a session this epoch yields `SESSION_NOT_FOUND` without
      forking anything.
- [x] **T019c** `TestWorkerDaemonStopAndSelfFenceCleanSidecarSessions` — both
      `selfFenceAndRotate` and `WorkerDaemon.Stop` reclaim every live sidecar session.

## Phase 3 — Green (implementation)

- [x] **T020** `internal/worker/daemon/sidecar_types.go` — topic/kind/status/error-code
      constants, `SidecarEvent`, `SidecarTurnRecord`, the three request/response DTOs,
      `SidecarSessionStatus`, the `sidecarBusinessError` wrapper, exported sentinels and
      `SidecarErrorCode`.
- [x] **T021** `internal/worker/daemon/sidecar_manager.go` — `SidecarSession` /
      `SidecarOpener` seams, default executor-backed opener, `SidecarManager` with slot
      registration, `opMu` bounded lifecycle lock, claim/preempt/reuse state machine,
      `Ask`/`Get`/`Reset`, `CleanupNode`/`CleanupAll`, turn + idle timers.
- [x] **T022** Streaming redaction + publish path inside `sidecar_manager.go` — per-turn
      `pending` buffer fed through `ScrubStreamChunk`, final residue flushed through
      `Scrub`, all events published to `SidecarEventsTopic` with a bounded context.
- [x] **T023** `internal/worker/daemon/sidecar_client.go` — `SidecarRPCError` and the three
      `InvokeSidecar*` helpers over `InvokeMethodWithContent`.
- [x] **T024** `internal/worker/daemon/daemon.go` wiring — `Options.SidecarManager`,
      default construction in `New`, three routes in `RegisterHandlers`, the three
      handlers, `runNodeTask` registry creation + `RegisterNode`/`defer CleanupNode` +
      `execReq.LiveSessions`, and cleanup on abort, self-fence and `Stop`.

## Phase 4 — Refactor & verification

- [x] **T030** `gofmt -l` clean and `go vet ./internal/worker/daemon/` clean.
- [x] **T031** `go test ./internal/worker/daemon/ -count=1 -race`,
      `go test ./internal/worker/... -count=1` and whole-repo `go test ./... -count=1`
      green.
- [x] **T032** `go run ./scripts/check-go-quality.go` green.
- [x] **T033** Write `/.sofa/artifacts/summary.md` with the slice summary and verification
      evidence.
