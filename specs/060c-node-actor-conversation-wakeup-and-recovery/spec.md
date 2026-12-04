# Feature Specification: NodeActor Conversation, Wake-up and Recovery (060c)

**Feature Branch**: `060c-node-actor-conversation-wakeup-and-recovery`
**Slice**: Stage 6 Batch 3, part 1 of 2
**Blueprint**: `docs/stage6/060c-node-actor-conversation-wakeup-and-recovery.md`

## 1. Goal

Give every `NodeActor` one persisted, append-only **board conversation** interleaved with its
checkpoints on a single repo-wide monotonic `TimelineSeq`, so that:

1. a restarted/rerun epoch replays one chronological prompt timeline instead of a diary-only summary;
2. a human board message can wake a node that is `FAILED`, `WAITING_HUMAN`, `PAUSED` or `RUNNING`
   (but never a `SUCCEEDED` node) through an epoch bump — not through prompt text;
3. an operator rerun can either keep the conversation or clear it, and a cascaded sibling reset never
   inherits the rerun `Reason` that belongs to the rerun target only;
4. the worker binds checkpoint + conversation + not-yet-drained interjections in a single
   `BootstrapSessionContext` call so a message can never be delivered twice;
5. outbound board text and the reported `DecisionRequest` are scrubbed by the 068 redactor.

## 2. Non-Goals

- No REST/WebSocket handler, no `web/` UI, no `internal/cli/` flag (Stage 6 slices `060d`/`060e`).
- No HCL decoding change; `golden` block registration, `dynamic`, `for_each`, `depends_on` untouched.
- No checkpoint rewrite: an existing `CheckpointRecord` is never mutated after completion.
- No new container/exec coupling inside `internal/actor/node`.
- No new `//go:build integration` test; Tier 1 stays offline and deterministic.

## 3. Invariants

| ID | Invariant |
|----|-----------|
| I1 | `TimelineSeq` is strictly monotonic per node and never reused across checkpoints **and** conversation entries. |
| I2 | The conversation is append-only; entries are only ever marked `Archived`, never rewritten in place. |
| I3 | A completed `CheckpointRecord` is never rewritten; `Seq` stays the 1-based per-node checkpoint ordinal. |
| I4 | `PendingUnrepliedHumanCount` only increases on a `human_message` entry and only resets to `0` on a successful agent reply or a `ClearConversation` rerun; `decision_response` never counts. |
| I5 | A rejected wake-up (`SUCCEEDED`/`FALLBACK` regardless of pause, trap card pending, stale epoch) mutates nothing and returns an explicit error code. |
| I6 | `FAILED` wake-up keeps `QCLedgerSnapshot` and `Checkpoints`; only `ResetForRerun` clears them, so a failed-node recovery never routes through it. |
| I7 | `BootstrapSessionContext` reads checkpoints, conversation and pending interjections inside one `a.mu` critical section and drains what it returns; the epoch must match exactly (`0` included) and the local control plane takes its mutex before reading the epoch. |
| I8 | A targeted wake/rerun of node A never changes the status of a sibling `FAILED` node B. |
| I9 | `Reason` reaches only the rerun target node; cascade siblings receive `Reason: ""`. |
| I10 | The timeline replays only `COMPLETE` checkpoints with a valid `FinalSHA` up to the watermark the recovery actually aligned to (`RecoveryResult.Record.Seq`). |
| I11 | An interjection drained by the bootstrap is delivered exactly once: it is merged into the timeline when it has no mirrored `human_message` and deduplicated when it does. |
| I12 | The generated pause diary is scrubbed by the execution redactor **before** `SaveCheckpoint`, not only on the returned outcome. |
| I13 | Board state (`conversation`, `UnrepliedHumanCount`) is refreshed at every phase boundary; only the startup read is the atomic bootstrap. |

## 4. User Stories

### P1 — Persisted conversation with interleaved replay

As an operator I want the node board conversation to survive a worker restart so the resumed agent
sees *when* it asked a question relative to *which* checkpoint.

**Acceptance scenarios**

1. Given a node that produced checkpoint #1 and then received two board messages, when
   `BootstrapSessionContext` is called, then it returns the checkpoint with a non-zero `TimelineSeq`,
   both `human_message` entries, `UnrepliedHumanCount == 2` and `RestoredCheckpointSeq == 1`.
2. Given the bootstrap response, when the runner builds the Turn-1 prompt, then
   `## Interleaved Node Timeline` appears exactly once and no `## Historical Checkpoint Diary Summary`
   is injected in addition.
3. Given two consecutive `BeginCheckpoint` calls, then the second `TimelineSeq` is strictly greater
   than the first, and a conversation entry appended in between falls strictly between them.

### P2 — Smart wake-up per node status

As an operator I want a board message to behave correctly for every node status.

**Acceptance scenarios**

| Status | Expected |
|--------|----------|
| `RUNNING` | existing mid-flight interjection injection (unchanged) |
| `PAUSED` / `ManualPaused` / `RunPaused` | message recorded, no dispatch, status and epoch unchanged |
| `WAITING_HUMAN` + non-trap pending card | card `ANSWERED` with the chat text as `AnswerText`/`AnsweredAt`, epoch++, `QUEUED_SLOT`, dispatch |
| `WAITING_HUMAN` + `trap_human`/`trap_pr_closed` card | rejected with `ErrInvalidDecision`, epoch unchanged |
| `FAILED` | epoch++, `QUEUED_SLOT`, `QCLedgerSnapshot` retained, dispatch |
| `SUCCEEDED` / `FALLBACK` (with or without a pause) | rejected with `ErrInvalidState`, epoch unchanged, board/FIFO/counter byte-identical |

### P3 — FAILED recovery with `CurrentEpoch++`

As an operator I want to revive one failed node without resurrecting its failed siblings.

**Acceptance scenarios**

1. Given nodes A and B both `FAILED` and Run `FAILED`, when A is woken, then Run becomes `RUNNING`,
   A becomes `QUEUED_SLOT` and B stays `FAILED`.
2. Given a stale-epoch `NotifyNodeEvent`, when it is applied twice, then the second application is
   idempotent (`Accepted: true`, no additional epoch bump, no status change).
3. Given a `FAILED` node with a persisted `QC-001` ledger, when it is woken by a board message, then
   the new epoch keeps `QCLedgerSnapshot`, runs a full fresh `max_qc_rounds` quota, restores the open
   blocker into the work prompt and lets the QC audit see the human instruction and pass.
4. Given `WakeFailedNode` while `ManualPaused`, or with `ClearConversation: true`, or when the node
   RPC is rejected, then the run document is unchanged (status, `ManualPaused`, `ErrorMessage`, epoch)
   and no node state is cleared.

### P4 — Targeted rerun reason and 068 redaction

**Acceptance scenarios**

1. Given a rerun of node A with `Reason: "fix flaky test"`, then only A's `ResetForRerunReq` carries
   the reason; every cascade sibling carries `Reason: ""` and `ClearConversation: false`.
2. Given `ClearConversation: true`, then every existing conversation entry is archived (never
   deleted), `PendingInterjections` is emptied, the counter is reset to `0` and a non-empty `Reason`
   is appended as the first counted `human_message` of the new conversation.
3. Given `ClearConversation: false`, then the history stays visible behind a fresh `rerun_divider`
   entry and a non-empty `Reason` is appended as a counted `human_message` entry.
   Given `ClearConversation: true`, the divider is unnecessary because the archive boundary already
   marks the restart.
4. Given a known secret token inside `PostBoardMessage.Text` or `DecisionRequest.Question/Context/
   Options`, when the daemon reports it, then the persisted value never contains the token.
5. Given a known secret token inside the automatically generated pause diary (`OpenQuestions` /
   `Completed`), when the runner checkpoints, then the persisted `CheckpointRecord.Diary` and the
   reported outcome are both scrubbed — the diary is scrubbed **before** `SaveCheckpoint`.

## 5. Scope Lock

Allowed change surface:

- `internal/checkpoint/model.go`
- `internal/actor/node/{types.go,actor.go,control_plane_client.go,node_test.go}`
- `internal/actor/run/{types.go,run_actor.go,run_actor_test.go}` (plus the test-only
  `internal/actor/run/real_node_wakeup_test.go`)
- `internal/worker/runner/{types.go,worker_runner.go,prompt_contract.go,runner_test.go}`
- `internal/worker/daemon/{daemon.go,daemon_test.go}`
- `specs/060c-node-actor-conversation-wakeup-and-recovery/**`

Everything else is out of scope; a compile break outside this list is fixed at the call site only.

## 6. Success Criteria

- `gofmt -l .` empty, `go vet ./...` clean.
- `go test ./internal/checkpoint/... ./internal/actor/node/... ./internal/actor/run/... ./internal/worker/runner/... ./internal/worker/daemon/... -count=1 -race` green.
- `go test ./... -count=1` green.
- `tasks.md` has zero unchecked tasks.
