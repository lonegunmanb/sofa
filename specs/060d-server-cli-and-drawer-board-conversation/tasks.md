# Tasks: 060d

Legend: `(RED)` failing test written and run first · `(GREEN)` minimal implementation ·
`(REFACTOR)` cleanup with tests green.

## Phase 1 — Server RED

- [x] T1.1 (RED) `internal/server/server_test.go`
      `TestGetNodeLogsConcatenatesAcrossEpochsWithout404`.
- [x] T1.2 (RED) `TestGetNodeLogsTailLinesTruncatesAndSetsHeader`.
- [x] T1.3 (RED) `TestPostBoardMessageRoutesAndAutoWake`.
- [x] T1.4 (RED) `TestPostBoardMessageRejectsSucceededAndTrap`.
- [x] T1.5 (RED) `TestRerunNodeClearConversationPassthrough`.
- [x] T1.6 (RED) Extend `memBackend.EnqueueInterjection`/`GetNodeState` fake semantics to mirror
      `NodeActor` wake/rejection, and record `rerunCalls`.

## Phase 2 — Server GREEN

- [x] T2.1 (GREEN) `handlers.go`: `NodeDetailResponse.Conversation` /
      `PendingUnrepliedHumanCount`, populated in `handleGetNode`.
- [x] T2.2 (GREEN) `handlers.go`: `handleListBoardMessages`, `handlePostBoardMessage` with
      `RunPaused` derivation and typed 409 mapping.
- [x] T2.3 (GREEN) `handlers.go`: `handleRerunNode` accepts `clear_conversation`.
- [x] T2.4 (GREEN) `handlers.go`: `handleGetNodeLogs` cross-epoch concat + `tail_lines` +
      empty-NDJSON + newline guard.
- [x] T2.5 (GREEN) `server.go`: `GET/POST .../messages`, `diary-messages` alias.

## Phase 3 — CLI RED

- [x] T3.1 (RED) `TestRerunCommandClearChatFlag`.
- [x] T3.2 (RED) `TestInterjectCommandAliases`.

## Phase 4 — CLI GREEN

- [x] T4.1 (GREEN) `ops_cmd.go`: `--clear-chat` and `clear_conversation` body.
- [x] T4.2 (GREEN) `ops_cmd.go`: `comment`/`msg` aliases and auto-resume output.

## Phase 5 — Web RED

- [x] T5.1 (RED) `web/src/__tests__/board-conversation.spec.ts` chat stream ordering, inline
      decision card, rerun divider.
- [x] T5.2 (RED) Cross-epoch live Agent reply with preserved `e1` history and no 404 banner.
- [x] T5.3 (RED) Update `run-dag-ws.spec.ts` and `waiting-human-contract.spec.ts` selectors/URLs.

## Phase 6 — Web GREEN

- [x] T6.1 (GREEN) `types.ts` conversation projection and board message types.
- [x] T6.2 (GREEN) `client.ts` option-object APIs.
- [x] T6.3 (GREEN) `RunDetailView.vue` shallowRef, in-place log buckets + microtask batching,
      dual-address normalization, drawer refresh signals.
- [x] T6.4 (GREEN) `NodeInspectorDrawer.vue` Board Conversation, rerun clear checkbox, chat
      input, log tail window and load-earlier control, dedupe/order.

## Phase 7 — Refactor

- [x] T7.1 (REFACTOR) Extract pure helpers for log truncation, conversation ordering and wake
      mapping; keep every suite green.

## Phase 8 — Verification

- [x] T8.1 `gofmt -l .` empty.
- [x] T8.2 `go vet ./...` clean.
- [x] T8.3 `go test ./... -count=1` green.
- [x] T8.4 `npm --prefix web run typecheck` clean.
- [x] T8.5 `npm --prefix web test -- --run` green.
- [x] T8.6 `go run ./scripts/build-webui.go`.

## Phase 9 — QC Round 1 Repairs (each RED before GREEN)

- [x] T9.1 (RED→GREEN) QC-001 `TestBoardMessageTransportRefusalsMapToConflict`: transport-shaped
      actor refusals for `SUCCEEDED`, `trap_human` and `trap_pr_closed` map to `409` on both
      `POST .../messages` and `POST .../diary-messages`; `translateNodeError`/`decodeBoardMessageError`
      tolerate the message-only Dapr gRPC boundary.
- [x] T9.2 (RED→GREEN) QC-002 `TestGetNodeLogsRejectsNonPositiveTailLines` plus the exact-fit sparse
      case in `TestGetNodeLogsTailLinesStopsOlderReadsAndScopesTruncation`: `tail_lines<=0` is `400`,
      and `X-Sofa-Logs-Truncated` is only set when records were really omitted.
- [x] T9.3 (RED→GREEN) QC-003 `TestGetNodeLogsStreamsShardsInEpochOrder`: unwindowed retrieval
      streams shard-by-shard in ascending epoch order with bounded buffering and no full-history
      buffering.
- [x] T9.4 (RED→GREEN) QC-004 `TestListBoardMessagesRouteContract`: `GET .../messages` returns
      `404` for an unknown node/run, `503` for unavailable node state, and always an array
      `conversation`.
- [x] T9.5 (RED→GREEN) QC-005 `TestInterjectReportsAuthoritativeAutoResume`: `auto_resumed` comes
      from the per-request epoch transition, not the post-read status; already-queued posts report
      `false` and an immediate `RUNNING` wake reports `true`.
- [x] T9.6 (RED→GREEN) QC-006 `board-conversation.spec.ts` "…refreshes lightly on board frames" and
      "falls back to a single run-wide decision query only for a non-worker trap host": workers never
      issue `listDecisions`, the bounded fallback is limited to non-worker trap hosts, and the
      debounced refresh is one `getNode` read with no log re-download.
- [x] T9.7 (RED→GREEN) QC-007 the same spec asserts the historical question, the chosen option and
      the operator's supplemental explanation are rendered distinctly in timeline order.
- [x] T9.8 (RED→GREEN) QC-008 `web/src/__tests__/live-log-batches.spec.ts`: every separately flushed
      live batch renders for single-address and dual-address nodes (`liveLogBatchSeq` →
      `live-logs-seq`).
- [x] T9.9 (RED→GREEN) QC-009 durable boundary regressions:
      `TestGetNodeLogsSkipsMissingShardsAndGuardsNewlines` (existing node with all shards missing,
      newline boundary guard) and the e1→e2 transition on the verified decision POST with an
      epoch-pinned log request treated as a failure in `board-conversation.spec.ts`.

## Phase 10 — QC Round 2 Repairs (each RED before GREEN)

- [x] T10.1 (RED→GREEN) QC-001 `TestDaprBackendBoardRefusalsMapToConflict`
      (`internal/server/server_trap_projection_test.go`) drives a message-only conflict error through
      the real `daprBackend` on both `POST .../messages` and `POST .../diary-messages` for
      `SUCCEEDED`, `trap_human` and `trap_pr_closed`, asserting `409`; `translateNodeError` no longer
      duplicates the sentinel prefix.
- [x] T10.2 (RED→GREEN) QC-002 `TestGetNodeLogsRejectsSuppliedEmptyTailLines` and
      `TestGetNodeLogsTailTruncationRequiresRealRecords`: a supplied-but-empty/whitespace
      `tail_lines` is `400`, and `X-Sofa-Logs-Truncated` is only advertised after an unknown
      older-shard metadata read actually finds a record.
- [x] T10.3 (RED→GREEN) QC-005 `TestInterjectReportsAuthoritativeAutoResume` +
      `TestNodeActor_EnqueueInterjectionAlreadyQueuedIsNotAWake`: `auto_resumed` is now the
      actor-reported per-request wake outcome (`EnqueueInterjectionResp.AutoResumed`), true only for
      the wake that bumps the epoch, and the CLI performs a single projection read.
- [x] T10.4 (RED→GREEN) QC-009 the e1→e2 transition test now emits and asserts the epoch-2
      `assistant_message_delta` alongside `board_message`, proving the live delta reaches the log
      viewer without any `/logs` re-download.
- [x] T10.5 (RED→GREEN) QC-010 "keeps the in-flight log history and re-enables Refresh when a board
      frame lands mid-open": `refreshBoardProjection` no longer advances the selection fence, so the
      deferred history lands and its `loading` finalizer runs.
- [x] T10.6 (RED→GREEN) QC-011 "never reuses another node's merged projection when switching between
      equal-sized buckets": the merge memo is keyed on the selection key plus the archived/live array
      identities and the batch revision.
- [x] T10.7 (RED→GREEN) QC-012 `TestGetNodeProjectsRunOwnedTrapCard` + QC-016
      `TestPostBoardMessageRefusesRunOwnedTrapOnBothRoutes` and the actor-level
      `TestRunActorListDecisionsScopesRunOwnedTrapsToHost`: the selected node's RunActor-owned trap
      card is projected inline without a run-wide scan, and both board POST routes refuse a parked
      trap with a trap-specific `409` and zero mutation.
- [x] T10.8 (RED→GREEN) QC-013 `TestGetNodeLogsHugeTailWindowDoesNotPreallocate`: `writeNodeLogTail`
      caps its pre-read capacity at `tailWindowInitialCapacity` instead of allocating the requested
      window.
- [x] T10.9 (RED→GREEN) QC-014 `TestGetNodeBoardProjectionSkipsLogArchive` plus the
      "unrelated node traffic" assertion in `board-conversation.spec.ts`: `?projection=board` never
      opens the log archive, and only frames for the selected node's address aliases invalidate the
      drawer.
