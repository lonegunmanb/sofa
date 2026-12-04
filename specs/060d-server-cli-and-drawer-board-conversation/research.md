# Research: 060d

## Investigation notes

- `internal/session/diary.go` (060c) already defines `ConversationEntry` and the five kinds. The
  REST projection is a straight JSON marshal, so no new domain type is introduced.
- `node.GetNodeStateResp` (060c) already carries `Conversation` and
  `PendingUnrepliedHumanCount`; `handleGetNode` currently drops them.
- `node.EnqueueInterjection` already implements the full wake matrix (`FAILED` →
  `prepareHumanWakeLocked` + `deliverPendingNodeEvents` + dispatch; `WAITING_HUMAN` non-trap →
  answer cards + wake; terminal → `ErrInvalidState`; pending trap → `ErrInvalidDecision`).
  The HTTP layer therefore only needs to pass `RunPaused` and map the two typed errors to 409.
- `run.RerunNodeReq.ClearConversation` and `NodeActor` archival already exist in 060c; the
  handler currently drops the field from the request body.
- `handleGetNodeLogs` currently resolves a single epoch and returns 404 when that shard is
  missing, which is the cross-epoch `404`断层 described in the blueprint.
- `daemon.NodeLogBlobKey(runID, nodeAddr, epoch)` produces `runs/<run>/logs/<node>/e<N>.jsonl`;
  `blob.Store.Get` returns `blob.ErrNotFound` for missing shards.
- `RunDetailView.vue` copies the live-log array on every `sofa-events` frame
  (`[...existing, logEv]`), an `O(E^2)` copy that must become an in-place bucket push batched by
  `queueMicrotask`.
- `NodeInspectorDrawer.vue` still renders the old `Interjection Timeline`
  (`PENDING`/`DRAINED`) and only fetches one epoch of logs.
- Web tests mock at the `fetch` boundary; `waiting-human-contract.spec.ts` asserts the exact
  in-flight URL list, so switching the drawer to `?tail_lines=500` requires updating that
  expectation.

## Hypotheses

1. Concatenating archived shards and skipping `blob.ErrNotFound` removes every legitimate 404.
2. Reading newest-epoch-first until `K` lines are collected bounds S3 round-trips to the newest
   epochs only.
3. Deriving `RunPaused` server-side is sufficient; a client-supplied pause flag is untrusted.

## RED evidence

### Phase 1 — `go test ./internal/server/... -count=1`

The five new tests were run before any handler change. Observed failure modes:

- `TestGetNodeLogsConcatenatesAcrossEpochsWithout404` / `...TailLinesTruncatesAndSetsHeader`:
  `handleGetNodeLogs` resolved a single epoch → `404 page not found` for the unarchived current
  epoch, and no `X-Sofa-Logs-Truncated` header existed.
- `TestPostBoardMessageRoutesAndAutoWake` / `TestPostBoardMessageRejectsSucceededAndTrap`:
  `POST .../messages` was unrouted → `404 page not found`; the `diary-messages` handler never
  derived `RunPaused` and mapped neither `node.ErrInvalidState` nor `node.ErrInvalidDecision`.
- `TestRerunNodeClearConversationPassthrough`: `clear_conversation` was absent from
  `NodeDetailResponse`/rerun request decoding, so the backend never archived the conversation.

### Phase 3 — `go test ./internal/cli/... -count=1`

- `TestRerunCommandClearChatFlag`: `unknown flag: --clear-chat`.
- `TestInterjectCommandAliases`: `unknown command "comment" for "sofa"` / `unknown command "msg"`.

### Phase 5 — `npm --prefix web test -- --run` (verbatim, 4 failures / 77 passed)

```text
 FAIL  src/__tests__/board-conversation.spec.ts > ... > renders human/agent bubbles, inline decision cards, and the rerun divider in timeline_seq order
189|     expect(wrapper.find('[data-testid="board-conversation"]').exists()…
   |                                                                         ^

 FAIL  src/__tests__/board-conversation.spec.ts > ... > keeps e1 history and streams the agent reply live after answering a decision into e2
Error: Cannot call trigger on an empty DOMWrapper.
 ❯ src/__tests__/board-conversation.spec.ts:298:63

 FAIL  src/__tests__/run-dag-ws.spec.ts > ... updates node status/epoch, and appends live sofa-events logs
AssertionError: expected undefined to be defined
 ❯ src/__tests__/run-dag-ws.spec.ts:214:27
      ([u]) => String(u) === '/api/v1/runs/run-42/nodes/worker.plan/messages'

 FAIL  src/__tests__/waiting-human-contract.spec.ts > QC-001: never exposes or submits the previous node approval after the selection changes
AssertionError: expected [ …(2) ] to deeply equal [ …(2) ]
  [
    "/api/v1/runs/run-1/nodes/worker.a",
-   "/api/v1/runs/run-1/nodes/worker.a/logs?tail_lines=500",
+   "/api/v1/runs/run-1/nodes/worker.a/logs",
  ]

 Test Files  3 failed | 6 passed (9)
      Tests  4 failed | 77 passed (81)
```

## Deviations from the blueprint (with justification)

1. **Pending-decision fallback kept.** The drawer still calls
   `listDecisions({run_id, status:'PENDING'})` and **unions** the result with the node's inline
   `decision_cards` (inline wins on card-id collision) instead of relying on the inline
   projection alone. `waiting-human-contract.spec.ts`, `node-inspector-artifacts.spec.ts` and
   `trap-decision-cards.spec.ts` are outside the slice scope and assert the run-wide list is
   consulted; the union also keeps the slice compatible with servers that publish only one of the
   two sources. Cards that already have an inline `decision_request` transcript row are excluded
   from the standalone `Pending Decisions` list, so a `[data-decision-id]` node is never rendered
   twice.
2. **The drawer reads the conversation from `GET .../nodes/{node_id}`.** `NodeDetailResponse.conversation`
   is already the same projection, so re-reading `GET .../messages` on every refresh would double
   the round-trips. `getNodeMessages` is still implemented and typed as the contract-complete
   client for the dedicated route (used by the CLI/HTTP contract tests and available to callers
   that only need the conversation).
3. **CLI `interject` node-detail re-read is best-effort.** `EnqueueInterjectionResp` carries only
   FIFO queue state (`status` = `InterjectionStatus`), so the command re-reads the node projection
   to print `status`/`epoch`/`auto_resumed`; when that read fails it degrades to
   `queue_status=<interjection status>, epoch=<resp.Epoch>` instead of failing a successful
   enqueue. This keeps the pre-existing `TestOpsAndDecisionsRespondAutoPopulatesCardMetadata`
   fake server (which serves no node projection) green.
4. **Pre-existing unrelated failure.** `internal/sandbox/runtime` `TestBuildRunArgsMatrixAndGuards`
   fails at baseline (it asserts `--init` for a detached layout that `spec.go` deliberately omits).
   Neither file is touched by this slice.
