# Implementation Plan: 060d

## Constitution Check

| Principle | Decision |
|-----------|----------|
| I. Spec-First | `spec.md`, `plan.md`, `data-model.md`, `contracts/`, `research.md`, `quickstart.md`, `tasks.md` authored before production code. |
| II. Strict TDD | Server, CLI and Vue tests are written and observed failing before each green step; tasks are ordered Red → Green → Refactor. |
| III. Pure Core & Real-Dependency Boundaries | New log windowing/ordering/error mapping helpers are pure functions in `internal/server`; handlers only wire `Backend`/`BlobStore`. |
| IV. Runtime Enforcement | Posting fails closed on `SUCCEEDED`/`trap`; the API maps typed `node.ErrInvalidState`/`node.ErrInvalidDecision` to `409`; no prompt trust. |
| V. Parity | REST routes share the same `Backend.EnqueueInterjection` used by Dapr and in-memory backends; CLI and dashboard consume identical contracts. |
| VI. Surgical Sizing | Single slice across one server handler group, one CLI command group and one drawer; no HCL/actor/plan changes; no `golden` re-implementation. |
| Anti-Monolith | Touches only the six scoped areas listed in the blueprint §2; actor/plan untouched. |

No exceptions requested; Complexity Tracking table is empty.

## Per-file change list

### Backend

1. `internal/server/handlers.go`
   - `NodeDetailResponse`: add `Conversation []session.ConversationEntry json:"conversation,omitempty"`
     and `PendingUnrepliedHumanCount int json:"pending_unreplied_human_count"`.
   - `handleGetNode`: populate both from `GetNodeStateResp` for `worker` nodes.
   - `handleGetNodeLogs`: rewrite to support:
     - `?epoch=N` exact behavior (unchanged);
     - otherwise validate run+node, then read `1..CurrentEpoch`, skipping
       `blob.ErrNotFound`; `?tail_lines=K` reads `CurrentEpoch..1` and stops at `K` lines;
       emit chronologically; `X-Sofa-Logs-Truncated: true` on truncation; empty NDJSON body
       when nothing is archived; `\n` separator guard.
   - `handleRerunNode`: accept `clear_conversation` and pass it through.
   - Add `handleListBoardMessages` (GET) and `handlePostBoardMessage` (POST). Posting derives
     `RunPaused` from `RunState.ManualPaused` and maps typed node errors to `409`.
   - Pure helpers: `parseTailLines`, `readNodeLogShards`, `writeNDJSONShards`,
     `decodeNodeBackendError`.

2. `internal/server/server.go`
   - `authed.Get/Post("/runs/{run_id}/nodes/{node_id}/messages", ...)`.
   - Keep `POST .../diary-messages` pointing at `handlePostBoardMessage`.

3. `internal/server/server_test.go`
   - Extend `memBackend` to mirror `NodeActor` posting semantics (terminal/trap rejection,
     `WAITING_HUMAN`/`FAILED` wake, run wake on dispatch).
   - Add the five tests from blueprint §4.

### CLI

4. `internal/cli/ops_cmd.go`
   - `newRerunCommand`: `--clear-chat` → `clear_conversation: true` (always send a JSON object).
   - `newInterjectCommand`: `Aliases: []string{"comment", "msg"}`; print
     `auto_resumed=<bool> epoch=<n> status=<s>`.

5. `internal/cli/command_test.go`
   - `TestRerunCommandClearChatFlag`, `TestInterjectCommandAliases` against an `httptest` server.

### Web

6. `web/src/api/types.ts`
   - `ConversationEntry`, `NodeDetailResponse.conversation`,
     `pending_unreplied_human_count`, `BoardMessageRequest/Response`.
7. `web/src/api/client.ts`
   - `getNodeLogs(runId, nodeAddr, opts?)`, `getNodeMessages`, `postBoardMessage`,
     `rerunNode(..., opts?)`.
8. `web/src/views/RunDetailView.vue`
   - `shallowRef` run; address+canonical address live-log bucket normalization; in-place push +
     `queueMicrotask` batch; forward `board_message`/`human_interjection`/node-change signals.
9. `web/src/components/NodeInspectorDrawer.vue`
   - Replace `Interjection Timeline` with `Board Conversation`; inline decision cards;
     rerun divider and archived toggle; bottom chat input; `Clear conversation history`;
     `tail_lines=500` + newest-300 window + “Load earlier logs”; dedupe/order combined logs;
     debounced refresh on board/run events; single fallback `listDecisions` only for a
     `WAITING_HUMAN` non-worker host with no cards.
10. `web/src/__tests__/board-conversation.spec.ts` (new) plus selector/URL updates in
    `run-dag-ws.spec.ts` and `waiting-human-contract.spec.ts`.

## Verification gates

```
gofmt -l .
go vet ./...
go test ./... -count=1
npm --prefix web run typecheck
npm --prefix web test -- --run
go run ./scripts/build-webui.go
```
