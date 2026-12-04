# Tasks: 060d

Legend: `(RED)` failing test written and run first · `(GREEN)` minimal implementation ·
`(REFACTOR)` cleanup with tests green.

## Phase 1 — Server RED

- [ ] T1.1 (RED) `internal/server/server_test.go`
      `TestGetNodeLogsConcatenatesAcrossEpochsWithout404`.
- [ ] T1.2 (RED) `TestGetNodeLogsTailLinesTruncatesAndSetsHeader`.
- [ ] T1.3 (RED) `TestPostBoardMessageRoutesAndAutoWake`.
- [ ] T1.4 (RED) `TestPostBoardMessageRejectsSucceededAndTrap`.
- [ ] T1.5 (RED) `TestRerunNodeClearConversationPassthrough`.
- [ ] T1.6 (RED) Extend `memBackend.EnqueueInterjection`/`GetNodeState` fake semantics to mirror
      `NodeActor` wake/rejection, and record `rerunCalls`.

## Phase 2 — Server GREEN

- [ ] T2.1 (GREEN) `handlers.go`: `NodeDetailResponse.Conversation` /
      `PendingUnrepliedHumanCount`, populated in `handleGetNode`.
- [ ] T2.2 (GREEN) `handlers.go`: `handleListBoardMessages`, `handlePostBoardMessage` with
      `RunPaused` derivation and typed 409 mapping.
- [ ] T2.3 (GREEN) `handlers.go`: `handleRerunNode` accepts `clear_conversation`.
- [ ] T2.4 (GREEN) `handlers.go`: `handleGetNodeLogs` cross-epoch concat + `tail_lines` +
      empty-NDJSON + newline guard.
- [ ] T2.5 (GREEN) `server.go`: `GET/POST .../messages`, `diary-messages` alias.

## Phase 3 — CLI RED

- [ ] T3.1 (RED) `TestRerunCommandClearChatFlag`.
- [ ] T3.2 (RED) `TestInterjectCommandAliases`.

## Phase 4 — CLI GREEN

- [ ] T4.1 (GREEN) `ops_cmd.go`: `--clear-chat` and `clear_conversation` body.
- [ ] T4.2 (GREEN) `ops_cmd.go`: `comment`/`msg` aliases and auto-resume output.

## Phase 5 — Web RED

- [ ] T5.1 (RED) `web/src/__tests__/board-conversation.spec.ts` chat stream ordering, inline
      decision card, rerun divider.
- [ ] T5.2 (RED) Cross-epoch live Agent reply with preserved `e1` history and no 404 banner.
- [ ] T5.3 (RED) Update `run-dag-ws.spec.ts` and `waiting-human-contract.spec.ts` selectors/URLs.

## Phase 6 — Web GREEN

- [ ] T6.1 (GREEN) `types.ts` conversation projection and board message types.
- [ ] T6.2 (GREEN) `client.ts` option-object APIs.
- [ ] T6.3 (GREEN) `RunDetailView.vue` shallowRef, in-place log buckets + microtask batching,
      dual-address normalization, drawer refresh signals.
- [ ] T6.4 (GREEN) `NodeInspectorDrawer.vue` Board Conversation, rerun clear checkbox, chat
      input, log tail window and load-earlier control, dedupe/order.

## Phase 7 — Refactor

- [ ] T7.1 (REFACTOR) Extract pure helpers for log truncation, conversation ordering and wake
      mapping; keep every suite green.

## Phase 8 — Verification

- [ ] T8.1 `gofmt -l .` empty.
- [ ] T8.2 `go vet ./...` clean.
- [ ] T8.3 `go test ./... -count=1` green.
- [ ] T8.4 `npm --prefix web run typecheck` clean.
- [ ] T8.5 `npm --prefix web test -- --run` green.
- [ ] T8.6 `go run ./scripts/build-webui.go`.
