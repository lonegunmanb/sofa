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

Captured test output is appended here after Phase 1/3/5 tests are written and run. See
`tasks.md` for the exact commands and the observed failures.

```text
(pending — filled during Red phase)
```
