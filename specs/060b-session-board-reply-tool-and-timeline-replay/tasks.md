# Tasks — 060b Session Board Reply Tool and Timeline Replay

TDD order: every story lists its RED test task before its implementation tasks. All tasks are complete.

## Story 1 — Non-blocking `sofa_post_message` board reply tool

- [x] T001 (RED) Add failing test `TestSofaPostMessage_RejectsBlankMessage` in `internal/session/board_conversation_test.go` asserting a blank message yields `accepted:false` and never calls the board hook.
- [x] T002 (RED) Add failing test `TestUnrepliedHumanMessage_HardGateBlocksCompletionUntilBoardReply` asserting `sofa_complete_work` is rejected with the pending-board-message text, then accepted after a successful board reply, and that `EventBoardMessage` is emitted.
- [x] T003 Declare `ToolSofaPostMessage = "sofa_post_message"` in `internal/session/protocol_tools.go`.
- [x] T004 Add `postMessageSchemaJSON()` (single required non-blank `message` string, Markdown allowed) and mount the tool in `WorkProtocolTools` with kind `HostToolBoardReply` and no quota key.
- [x] T005 Implement `postMessageHandler` — trim/validate, persist via resolved board hooks, clear the unreplied counter, emit `EventBoardMessage`, return a normal non-handoff success output.
- [x] T005a (QC-001, RED) Add failing `TestSofaPostMessage_HookFailureKeepsHardGateActive`: configure the board hook to fail, assert `HostToolResultFailure` + `HandlerError`, no `EventBoardMessage`, and that `sofa_complete_work` stays hard-gated until a later successful reply. RED proven by temporarily reordering `postMessageHandler` to clear the counter/emit before the hook result (the test fails on the counter-preservation and event assertions), then restoring the correct order.

## Story 2 — Unreplied-message hard gate

- [x] T006 (RED) Add failing test `TestUnrepliedHumanMessage_HardGateBlocksCustomTerminateUntilBoardReply` asserting a custom terminate tool is rejected while the counter is non-zero.
- [x] T007 (RED) Add failing test `TestRunWorkPhase_InitialUnrepliedHumanCountBlocksCompletion` asserting `InitialUnrepliedHumanCount` seeds the gate.
- [x] T008 (RED) Add failing test `TestWaitForConfirmation_BoardReplyAllowedButPauseStillRequired` asserting read-only + `sofa_post_message` stay allowed while Gate 1 blocks mutating tools and completion.
- [x] T009 Add `HostToolBoardReply` kind, `unansweredHumanBoardMessageRejection` const, and `InitialUnrepliedHumanCount` / `OnEvent` / `BoardHooks` to `GateControllerConfig`.
- [x] T010 Track `unrepliedHumanMessages` under `g.mu`: seed, increment once per drained interjection, and emit exactly one `EventHumanInterjection` per message from the single drain helper.
- [x] T011 Reject `HostToolCompleteWork` / `HostToolCustomTerminate` while the counter is non-zero via `recordRejectedHandoff()` + `modelProtocolRejection(...)`.
- [x] T012 Clear the counter on accepted `sofa_post_message` and on `OutcomeWaitingHuman` rounds (`sofa_request_decision`, `sofa_pause_for_human`).
- [x] T013 Allowlist the board reply tool in `isAllowedDuringHumanPause` and count it as business progress without reserving quota.

## Story 3 — Deterministic interleaved timeline replay

- [x] T014 (RED) Add failing test `TestFormatInterleavedTimeline_ChronologicalWithRestoredWatermark` asserting `#1..#6` ordering, watermark placement after Checkpoint #2, `Archived` filtering, and determinism.
- [x] T015 Add `ConversationKind` consts and `ConversationEntry` with the exact JSON tags from the blueprint.
- [x] T016 Add `TimelineCheckpoint` (documented as avoiding the `internal/checkpoint` import cycle) and `BoardMessageHooks` with a `NoopControlHooks` implementation.
- [x] T017 Implement `FormatInterleavedTimeline` — filter archived entries, legacy `TimelineSeq == 0` checkpoints first by `Seq`, then a stable ascending `TimelineSeq` merge, verbatim watermark line after the restored checkpoint, and `[Agent Question]` / `[Human Decision Reply]` rendering.

## Story 4 — Single-turn pre-turn interjection merge

- [x] T018 (RED) Add failing test `TestRunWorkPhase_PreTurnInterjectionMergedIntoFirstTurn` asserting the message rides the first `InitialPrompt` only, that `InitialPrompt` is never resent, and that both events are emitted.
- [x] T019 Delete the isolated pre-turn interjection branch and `formatPreTurnInterjectionPrompt` in `internal/session/runner.go`.
- [x] T020 Add `mergePreTurnInterjections`, draining once when `!scheduledSent` and appending `## Latest Human Board Messages` plus the read-only/`sofa_pause_for_human` instruction when a pause is required.
- [x] T021 Wire `BoardHooks` / `InitialUnrepliedHumanCount` through `WorkSessionConfig` and publish the event sink once `emit` exists.
- [x] T022 Update the pre-existing session tests whose expectations encoded the split-turn behavior (`TestGate1_HumanInterjections_NormalAndWaitForConfirmation`, `TestPreTurnInterjection_CountsTowardCheckpointEveryRounds`).

## Story 5 — Event kinds

- [x] T023 (RED) Append `TestEventKindLabels_HumanInterjectionAndBoardMessage` in `internal/worker/daemon/daemon_log_metadata_test.go` asserting label mapping and 068 redaction.
- [x] T024 Append `EventHumanInterjection` and `EventBoardMessage` after `EventGatekeeperResult` so existing numeric values stay stable.
- [x] T025 Map both kinds to `"human_interjection"` / `"board_message"` in `eventKindLabel`.

## Story 6 — Verification

- [x] T026 `gofmt -l .` prints nothing.
- [x] T027 `go vet ./...` passes.
- [x] T028 `go test ./... -count=1` passes.
- [x] T029 `go test ./internal/session/... ./internal/worker/daemon/... -count=1` passes.
- [x] T030 Write the change summary to `/.sofa/artifacts/summary.md`.

## QC round 2 repairs

- [x] T031 (RED) Add `TestSofaPostMessage_ReplyInFlightKeepsNewerInterjectionPending` — a channel-blocked board hook keeps a reply in flight while `sofa_complete_work` drains a newer interjection; completion stays rejected after the reply returns and only the second reply releases the gate. RED proven by restoring the unconditional `unrepliedHumanMessages = 0` clear (`Messages: completion must stay rejected until the newer interjection is answered`).
- [x] T032 Replace the unconditional clear with `boardReplyBoundary()` + `acceptBoardReply(ack int)` so a reply acknowledges only the messages pending when it began, and snapshot the boundary in `postMessageHandler` before persistence.
- [x] T033 (RED) Add `TestFormatInterleavedTimeline_LegacyCheckpointsPrecedeSequencedItems` with out-of-order zero-`TimelineSeq` checkpoints and pin the byte-exact watermark line plus its adjacency to the restored checkpoint block. RED proven by collapsing the sort to `timelineSeq` only.
- [x] T034 (RED) Pin the byte-exact watermark in `TestFormatInterleavedTimeline_ChronologicalWithRestoredWatermark` (em dash, `(sha-two)` parenthetical, `authoritative and remain in effect`).
- [x] T035 (RED) Add `TestBoardGate_RuntimeDrainsEmitOneEventPerMessage` — one interjection during a built-in `view`, one during a host-tool call, exactly one event each, completion still rejected. RED proven by removing the `WrapHostTool` drain.
- [x] T036 (RED) Add `TestBoardGate_AcceptedHumanHandoffClearsPendingCount` covering accepted `sofa_pause_for_human` and `sofa_request_decision` from a non-zero count (`OutcomeWaitingHuman`).
- [x] T037 (RED) Add `TestSofaPostMessage_InvalidArgumentsPreservePendingCount` covering malformed JSON, missing `message`, blank `message`, and an unknown field from a non-zero count. RED proven by clearing the counter at handler entry.
- [x] T038 (RED) Assert live `publishedByID` redaction for both event kinds in `TestEventKindLabels_HumanInterjectionAndBoardMessage`. RED proven by publishing unscrubbed text on the pub/sub path.
- [x] T039 Re-run `gofmt -l .`, `go vet ./...`, `go test ./... -count=1`, and the targeted session/daemon suites.
