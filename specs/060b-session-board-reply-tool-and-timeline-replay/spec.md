# Feature Specification: Session Board Reply Tool & Interleaved Timeline Replay (060b)

**Feature Branch**: `060b-session-board-reply-tool-and-timeline-replay`
**Stage**: Stage 6 Batch 2 (P0)
**Blueprint**: `docs/stage6/060b-session-board-reply-tool-and-timeline-replay.md`
**Status**: Implemented

## 1. Goal

Give the Agent a first-class, non-blocking way to answer a human on the node board
(`sofa_post_message`), enforce deterministically that no human message is silently ignored
before a handoff, and replay checkpoint diaries + board conversation as one chronological
timeline in the first Work turn.

## 2. Non-Goals

- No `NodeActor` / `RunActor` persistence, wake-up, or `TimelineSeq` allocation (slice `060c`).
- No REST / CLI / Web dashboard surface (slice `060d`).
- No HCL schema change; `golden` decoding is untouched.
- No QC negotiation, quota, watchdog, or close-timeout behavior change.
- No secret scrubbing of the board message itself at the session layer (slice `060c` scrubs at
  the `WorkerDaemon` boundary; this slice only guarantees events flow through the existing 068
  redaction pipeline).

## 3. Frozen Invariants

1. **Stable `EventKind` numbering**: `EventHumanInterjection` and `EventBoardMessage` are appended
   after `EventGatekeeperResult`; every pre-existing numeric value stays unchanged.
2. **Single emitter**: `GateController` is the only component that emits `EventHumanInterjection`
   for a drained human interjection; `runner.go` never re-emits. Exactly one event per newly
   drained interjection.
3. **Non-blocking reply**: `sofa_post_message` never ends the turn (`roundComplete` stays false)
   and never reserves business-tool quota (`quotaKey == ""`).
4. **Hard gate determinism**: while `unrepliedHumanMessages > 0`, `sofa_complete_work` and every
   custom terminate tool are rejected with a protocol rejection naming `sofa_post_message`. No
   prompt instruction is relied upon.
5. **Monotonic timeline**: interleaving is strictly ascending by `TimelineSeq`; legacy
   checkpoints with `TimelineSeq == 0` sort first, by `Seq` ascending.
6. **Watermark text** is byte-frozen:
   `--- [Restored Workspace HEAD: Checkpoint #<seq> (<sha>) — uncommitted file edits after this point were rolled back on recovery, but all board messages below are authoritative and remain in effect] ---`
   and appears immediately after the matching checkpoint block, before any later item.
7. **Single initial prompt**: the first Work turn receives `InitialPrompt` merged with the drained
   board messages; `InitialPrompt` is never sent a second time.
8. **Gate 1 independence**: a `WaitForConfirmation == true` interjection still locks mutating
   tools and completion via `mustPauseForHuman`, regardless of the reply counter.
9. **Zero breakage**: `ControlHooks` remains byte-identical; `BoardMessageHooks` is optional and
   falls back to a no-op.

## 4. Acceptance Scenarios

1. Interleaved timeline: given `#1 human_message → #2 agent_reply → #3 Checkpoint #1 →
   #4 decision_request + Checkpoint #2 → #5 decision_response → #6 human_message`, the rendered
   timeline is ordered `#1..#6`, the watermark lands immediately after Checkpoint #2 and before
   `#5`, `Archived: true` entries are filtered, and output is deterministic.
2. Pending reply gate: a non-blocking interjection rejects `sofa_complete_work` and a custom
   terminate tool with the pending-board-message text; `sofa_post_message` invokes the hook,
   emits `EventBoardMessage`, clears the counter, and the next completion passes.
3. Wait-for-confirmation composition: read-only tools and `sofa_post_message` are allowed, while
   mutating tools and completion stay blocked until `sofa_pause_for_human` yields
   `OutcomeWaitingHuman`.
4. First-turn unification: a pre-queued interjection arrives in Turn 1 together with
   `InitialPrompt`, is absent from Turn 2 (no repeated initial prompt), and emits one
   `EventHumanInterjection`.
5. Log metadata: `EventHumanInterjection` / `EventBoardMessage` map to `"human_interjection"` /
   `"board_message"` and their text passes through the 068 redaction pipeline.

## 5. Measurable Outcomes

- `gofmt -l .` clean, `go vet ./...` clean, `go test ./... -count=1` green.
- New tests `internal/session/board_conversation_test.go` and the extended
  `internal/worker/daemon/daemon_log_metadata_test.go` cover all five scenarios.
- All pre-existing session tests (Gates 1–4, quota, checkpoint thresholds, negotiation,
  close timeout, watchdog cancel) remain green with only contract-aligned updates.
