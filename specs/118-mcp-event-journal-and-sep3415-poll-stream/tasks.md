# Tasks: Slice 118 — MCP event journal and SEP-3415 `poll` / `stream`

**Feature**: `specs/118-mcp-event-journal-and-sep3415-poll-stream/`
**Blueprint**: `docs/stage8/118-mcp-event-journal-and-sep3415-poll-stream.md`
**TDD order**: every RED task precedes its implementation task.

Legend: `[x]` done in this workspace. The host captures the workspace; no git command was run by the
agent.

## Phase 1 — Spec-first artifacts

- [x] T001 Author `spec.md` (problem statement, US1–US3, FR-001..FR-016, out of scope incl. every
      `082`–`093` IM artefact, success criteria).
- [x] T002 Author `plan.md` (Constitution Check, exact file table, data flow, decisions D1–D6, empty
      Complexity Tracking).
- [x] T003 Author `research.md` (R1–R10).
- [x] T004 Author `data-model.md` (journal state, cursors, observations, event catalogue, capacity
      sampling).
- [x] T005 Author `contracts/sep3415-events.md` (handshake, list, poll, stream, header and error
      matrix).
- [x] T006 Author `quickstart.md`.
- [x] T007 Author `tasks.md` (this file).

## Phase 2 — RED

- [x] T008 Add `TestMCPEventJournal_IdempotentDedupEvictionAndTruncatedCursor` to
      `internal/actor/mcpjournal/actor_test.go`: duplicate `EventID` returns the same `Seq`; `2055`
      appended entries leave the `2048`-entry window; `v1:<epoch>:1` returns `Truncated == true` with
      correct `HasMore` paging; a restarted actor keeps epoch/sequence continuity; a `73h`-old entry
      is evicted by age.
- [x] T009 Add `TestEventIngestor_StateDiffBoardReplyAndCapacityCooldown` to
      `internal/mcpserver/sep3415_events_test.go`: `RUNNING -> WAITING_HUMAN -> RUNNING -> SUCCEEDED`
      emits exactly one `run.state_changed` per transition, one `decision.requested`, one
      `decision.resolved`, one `node.attention_needed` for `FAILED` and one for rework; a
      `board_message` emits `node.board_replied`; two identical offline capacity snapshots emit a
      single `cluster.capacity_alert` inside the 5m cooldown; `sofa.control.event` returns the same
      entries with `event_name` and no forbidden payload keys.
- [x] T010 Add `TestSEP3415_PollStreamUmbrellaEventAndStopPublicDrain`: `events/poll(cursor:null)`
      returns `events: []` plus the tail cursor; `Mcp-Name` mismatch returns HTTP `400` + `-32020`;
      `events/stream` first frame is `notifications/events/active`, then a live
      `notifications/events/event` with `_meta.subscriptionId`, then a clamped-interval
      `notifications/events/heartbeat`; `StopPublic` closes the SSE stream in `< 100ms`.
- [x] T011 Run the focused RED command and record the failure evidence.

RED evidence (captured before the implementation landed, T011):

```text
$ go test ./internal/actor/mcpjournal/ -count=1
# github.com/lonegunmanb/sofa/internal/actor/mcpjournal
no non-test Go files in /workspace/internal/actor/mcpjournal
FAIL	github.com/lonegunmanb/sofa/internal/actor/mcpjournal [build failed]

$ go test ./internal/mcpserver/ -count=1 -run 'TestEventIngestor|TestSEP3415'
# github.com/lonegunmanb/sofa/internal/mcpserver_test
internal/mcpserver/sep3415_events_test.go: undefined: mcpserver.NewEventIngestor
internal/mcpserver/sep3415_events_test.go: undefined: mcpserver.RunObservation
internal/mcpserver/sep3415_events_test.go: f.srv.MCPEventIngestor undefined
                        (type *server.Server has no field or method MCPEventIngestor)
FAIL	github.com/lonegunmanb/sofa/internal/mcpserver [build failed]
```

GREEN evidence:

```text
$ go test ./internal/actor/mcpjournal/ -count=1
ok  	github.com/lonegunmanb/sofa/internal/actor/mcpjournal	3.393s

$ go test ./internal/mcpserver/ -count=1 -run 'TestEventIngestor|TestSEP3415'
ok  	github.com/lonegunmanb/sofa/internal/mcpserver	5.022s

$ go run ./scripts/check-go-quality.go
# gofmt/vet/full `go test ./... -count=1` clean (exit 0)
```

## Phase 3 — Journal actor

- [x] T012 Implement `internal/actor/mcpjournal/types.go`.
- [x] T013 Implement `internal/actor/mcpjournal/actor.go` (`Append`, `Query`, bounds, dedup, cursor
      codec, `SetStateManager`).
- [x] T014 Implement `internal/actor/mcpjournal/client.go` (Dapr `JournalClient` + `MemoryJournal`).
- [x] T015 Run `go test ./internal/actor/mcpjournal/ -count=1` green.

## Phase 4 — Ingestor and SEP-3415 wire

- [x] T016 Implement `internal/mcpserver/event_ingestor.go` (mirror, six diff producers, capacity
      cooldown, umbrella filter, `Poll`).
- [x] T017 Implement `internal/mcpserver/events_rpc.go` (descriptors, `events/list`, `events/poll`,
      SSE `events/stream`, header validation).
- [x] T018 Modify `internal/mcpserver/server.go` (events config, capability declaration, request
      dispatch, stream registry and `Close` drain).
- [x] T019 Run `go test ./internal/mcpserver/ -count=1` green.

## Phase 5 — Wiring

- [x] T020 Modify `internal/server/server.go` to construct the ingestor and expose
      `MCPEventIngestor()`.
- [x] T021 Modify `internal/server/ws_hub.go` to feed `sofa.run.events` deltas and `board_message`
      frames into the ingestor with zero actor calls.
- [x] T022 Modify `internal/cli/server_cmd.go` to register `MCPEventJournalActor` and inject the Dapr
      journal client through `server.Config.MCPJournal`.
- [x] T023 Run `go build ./...` and the focused suites.

## Phase 6 — Quality gate and artifact

- [x] T024 Run `gofmt -l`, `go vet ./...` and `go test ./... -count=1`.
- [x] T025 Run `go run ./scripts/check-go-quality.go`.
- [x] T026 Write `/.sofa/artifacts/summary.md`.

## Phase 7 — QC-001 repair (append on an empty batch)

- [x] T027 Refactor `JournalActor.Append` so the response cursor is the current log tail
      (`epoch`, `NextSeq-1`) instead of `out[len(out)-1].Seq`. RED: the new regression test panics
      with `index out of range [-1]` against the old expression. GREEN: nil, empty non-nil and
      all-duplicate batches all answer with the tail and never index `out`.
- [x] T028 Apply the identical tail rule to `MemoryJournal.Append` and skip persistence for a
      zero-entry batch that has nothing to normalize, so an empty append is a pure read.
- [x] T029 Add `TestAppend_EmptyBatchReturnsTailCursor` covering both journal implementations:
      nil batch, `[]AppendEntry{}`, empty batch on a non-empty journal, and an all-duplicate batch;
      assert an unchanged entry count/`NextSeq`, a stable epoch, and a cursor that round-trips
      through `Query` with no further entries.
- [x] T030 Document the append-tail rule in `specs/118-.../data-model.md`.

## Phase 8 — QC-002…QC-008 repair

- [x] T031 Repair QC-002 (read mirror). Replace the mutable mirror fields with an immutable
      `mirrorSnapshot` published through an `atomic.Pointer`, so a poll never takes the mutex a
      producer holds across `Journal.Append`. RED: `TestReadMirrorNeverSkipsRemoteAppends` leaves a
      hole (local seq 1, remote seq 2, local seq 3) and the old poll returned 3 for cursor 1.
      GREEN: a hole or a missing epoch triggers `refreshLocked`, which rebuilds the snapshot from
      `v1:<epoch>:0` so the suffix is contiguous.
- [x] T032 Add the mirror trust window (`mirrorTrustWindow = 30s`). A snapshot that has not been
      revalidated inside the window is renewed with one entry-free `Query`; if the journal epoch
      rotated, the snapshot is rebuilt instead of serving pre-rotation entries. RED: a rotated
      epoch was served from the stale mirror. GREEN: `trustedAt`/`renewed` plus a rebuild cover
      epoch rotation, remote-only appends and interleaved appends.
- [x] T033 Repair QC-003 (retention + cursor taxonomy). `queryEntries` now defaults to
      `now - MaxJournalAge` on every read path, a caller `maxAgeMs` may only narrow it, `evict`
      filters expired records wherever they sit (never assuming producer timestamp order), and a
      cursor this journal cannot honour (foreign epoch, past the tail, behind an expired gap)
      returns the real tail with `truncated: true` instead of echoing the foreign sequence.
- [x] T034 Add retention regressions: idle expiry and out-of-order timestamp eviction in
      `TestMCPEventJournal_IdempotentDedupEvictionAndTruncatedCursor`, empty-epoch recovery in
      `TestSEP3415_PollCursorErrorsAndPopulatedBootstrap` ("a cursor past the tail cannot hide
      future events"), and the wire-level expired-record case in
      `TestSEP3415_PollRetentionAndStreamGap`.
- [x] T035 Repair QC-004 (atomic batch). `validateAppendEntries` runs as a full pre-pass before any
      mutation in both `JournalActor.Append` and `MemoryJournal.Append`, so a rejected batch keeps
      entries, dedup records and `NextSeq` byte-identical. RED: a `[valid, missing-event_id]` batch
      committed the valid prefix and burned a sequence in `MemoryJournal`. GREEN:
      `TestAppend_RejectedBatchIsAtomic` asserts actor/memory parity and that the next valid append
      still receives `firstTail.Seq+1`.
- [x] T036 Repair QC-005 (transition loss). `seedRunStateSeqLocked` seeds each run's ordinal from
      the durable `evt_run_<run>_<n>` ledger on first observation, the baseline is committed only
      after `appendLocked` succeeds, and a failed `ListDecisions` read surfaces
      `errRunObservationUnavailable` instead of an empty decision snapshot. Covered by
      `TestObserveRunTransitionIdentitySurvivesRestartAndFailedAppend` and
      `TestRunObservationKeepsPendingCardsAcrossDecisionReadFailure`.
- [x] T037 Repair QC-006 (queue projection). `CapacitySnapshot` carries the global
      `PendingQueueDepth` once instead of copying it into every process record, and
      `queue_blocked` is evaluated against available capacity including the zero-healthy case.
      Covered by `TestObserveCapacityProjectsGlobalQueueOnce` and
      `TestCapacitySamplerRaisesQueueBlockedWithNoHealthyWorkers`.
- [x] T038 Sample the capacity registry once at sampler start, so a boot-time backlog is alerted
      immediately instead of one `CapacityInterval` later, and expose `Handler.ActiveEventStreams`
      for admission accounting.
- [x] T039 Repair QC-007 (stream lifecycle). Streams are keyed by `(Mcp-Session-Id, typed
      requestId)`; admission happens under the lock that `Close` takes, before any header is
      flushed (503 when shut down); each SSE write carries a `5s` deadline through
      `http.ResponseController`; and `Server.closeMCP` tears down MCP streams before it waits for
      the sampler. RED: a numeric `requestId: 7` cancelled a string-`"7"` stream. GREEN:
      `TestSEP3415_StreamCancellationIsSessionScoped` proves the id type is part of the identity,
      the owner-only cancellation still emits a final frame plus EOF, and a disconnect releases
      the slot.
- [x] T040 Render `_meta["io.modelcontextprotocol/subscriptionId"]` from the request id's logical
      value (`subscriptionIDFor`), so a string id is not echoed with JSON quotes. RED: the heartbeat
      test read `"100"` instead of `100`.
- [x] T041 Name the real stream end reason: `server_shutdown` for `StopPublic`,
      `client_cancelled` for `notifications/cancelled`, `client_disconnected` for a dropped
      connection.
- [x] T042 Repair QC-008 (boundary assertions). `TestSEP3415_PollStreamUmbrellaEventAndStopPublicDrain`
      now requires the active frame to be the first data frame, pins the ordered transition events,
      asserts the heartbeat's `_meta` subscription and cursor, and requires both the final
      `StreamEventsResult` (`reason: server_shutdown`) and EOF after `StopPublic`.
- [x] T043 Add `TestSEP3415_PollCursorErrorsAndPopulatedBootstrap`: null-cursor bootstrap against a
      populated ledger, `-32602` for a malformed cursor, truncation (not an error) for a foreign
      epoch, and a past-the-tail cursor that still sees the next transition.
- [x] T044 Add `TestSEP3415_StreamHeartbeatDefaultsAndClamp` (default 30s, floor 5s, ceiling 60s,
      `_meta` subscription id), `TestSEP3415_PollRetentionAndStreamGap` (retained replay, expired
      record never delivered, mid-stream ring gap re-signalled as a truncated active frame), and
      `TestEventIngestor_ProductionPubSubAndSamplerSeams` (non-board frames cause zero run-state
      reads, a board frame is observed without the ingestor reading run state, one run frame is
      exactly one read, and the registry sampler surfaces the global queue with no healthy worker).
- [x] T045 Run `gofmt -l`, `go vet ./...`, `go test ./... -count=1`, `-race` on the touched
      packages, and `go run ./scripts/check-go-quality.go`.
- [x] T046 Record the repair evidence in `/.sofa/artifacts/summary.md`, `research.md`,
      `data-model.md` and `contracts/sep3415-events.md`.
- [x] T047 Repair QC-009 (duplicate stream admission). `admitEventStream` now returns an error and
      stores the stream only when no live stream owns the same `(sessionID, requestID)` key, inside
      the same lock that observes `closed`; a duplicate is refused with JSON-RPC `-32600` before any
      SSE header is written, so the already-admitted stream keeps its registry entry and its drain.
      `unregisterEventStream` deletes only when the retiring stream still owns the key. RED evidence:
      with the duplicate check removed, `TestSEP3415_DuplicateStreamAdmissionRejectedAndDrainCoversStream`
      fails in 3s on "a refused duplicate must not open a second SSE body".
