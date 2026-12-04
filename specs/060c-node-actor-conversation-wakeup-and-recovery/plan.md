# Implementation Plan: 060c NodeActor Conversation, Wake-up and Recovery

## 1. Technical Context

| Item | Value |
|------|-------|
| Language | Go 1.x, module `github.com/lonegunmanb/sofa` |
| Actors | Dapr Actor (`internal/actor/node`), single `a.mu` critical section per mutation |
| Persistence | `NodeActor` state manager (`nodeStateKey`), `checkpoint.CheckpointRecord` |
| Session timeline | `internal/session` `ConversationEntry`, `TimelineCheckpoint`, `FormatInterleavedTimeline` |
| Runner | `internal/worker/runner` (`WorkerRunner`, `NodeControlPlane`, prompt contract) |
| Daemon | `internal/worker/daemon` (`WorkerDaemon.runNodeTask`, `RunnerNodeExecutor`) |
| Redaction | `internal/redact.Redactor.Scrub` (slice 068) |
| Tests | Tier 1 only: `go test`, testify, in-memory state manager, fake control planes |

## 2. Constitution Check

| Principle | Check | Result |
|-----------|-------|--------|
| I. Spec-First / Blueprint Fidelity | Every behaviour maps 1:1 to the 060c blueprint §3–§5; two textual conflicts reconciled and recorded in `research.md`. | PASS |
| II. Anti-Monolith Slicing | Deliberately one slice: timeline sequence + wake matrix + targeted rerun reason + bootstrap + redaction, all inside the node/run/runner/daemon boundary. No server, UI or CLI. | PASS |
| III. Mandatory TDD | `tasks.md` lists RED tasks before every GREEN task; RED failure output is captured in `research.md`. | PASS |
| IV. Two-Tier Testing | All new tests are Tier 1 (offline, in-memory fakes). No Dapr, no container, no network. | PASS |
| V. Never Re-implement `golden` | No HCL, DAG, variable, meta-attribute or `golden.*` code is touched. | PASS |
| VI. Fail-Closed Runtime Safety | Every wake path is decided by an epoch bump + `QUEUED_SLOT` transition inside the actor lock, never by prompt text; rejected paths return before any state write. | PASS |

## 3. Per-File Change List

### `internal/checkpoint/model.go`
- Add `TimelineSeq uint64 \`json:"timeline_seq,omitempty"\`` after `Seq`.
- No `Clone` change (value field is deep-copied by `*out = *rec`).

### `internal/actor/node/actor.go`
- `persistedNodeState`: `NextTimelineSeq uint64`, `Conversation []session.ConversationEntry`,
  `PendingUnrepliedHumanCount int`; `ensureDefaults` seeds `NextTimelineSeq`.
- `nextTimelineSeqLocked(state)` single allocator (also repairs a state whose
  `NextTimelineSeq` fell behind the highest persisted `TimelineSeq`).
- `BeginCheckpoint` stamps `TimelineSeq` in the same critical section as `Seq`.
- `appendConversationLocked` / `appendDecisionRequestLocked` / `invalidatePendingCardsLocked`
  producers for `human_message`, `agent_reply`, `decision_request`, `decision_response`,
  `rerun_divider`.
- `EnqueueInterjection`: status-aware wake matrix (`RunPaused` short-circuit, terminal rejection,
  `FAILED` recovery, `WAITING_HUMAN` non-trap auto-resume + card invalidation, trap rejection,
  paused record-only, `RUNNING` unchanged).
- `PostBoardMessage`, `ListConversation`, `BootstrapSessionContext` RPCs.
- `ResetForRerun`: `ClearConversation` + `Reason` consumption; existing epoch++/checkpoint-clear/
  QCLedger/`ClearInterjections` semantics preserved.
- `GetState` projects `Conversation` + `PendingUnrepliedHumanCount`.
- `SubmitDecision` appends the `decision_response` entry into the answered card entry.
- `ReportNodeOutcome` appends the `decision_request` entry when it creates a `DecisionCard`.

### `internal/actor/node/types.go`
- `EnqueueInterjectionReq.RunPaused`, `ResetForRerunReq.ClearConversation`.
- `GetNodeStateResp.Conversation` / `.PendingUnrepliedHumanCount`.
- `ListConversationReq/Resp`, `PostBoardMessageReq/Resp`, `BootstrapSessionContextReq/Resp`.

### `internal/actor/node/control_plane_client.go`
- `RemoteNodeControlPlane.ListConversation` / `.PostBoardMessage` / `.BootstrapSessionContext`
  mapping stale-epoch / error codes through `decodeFencedResp`/`mapErrorCode`.

### `internal/actor/run/types.go`
- `RerunNodeReq.ClearConversation`; `WakeFailedNodeReq/Resp`; `NotifyNodeEventReq/Resp`.
- `NodeController` gains `EnqueueInterjection` (plus `EnqueueInterjectionResp.Epoch`) on both the Dapr
  controller and the test fake: a failed-node wake reuses the node's human-message recovery path
  instead of the destructive `ResetForRerun`.

### `internal/actor/run/run_actor.go`
- `RerunNode`: `Reason` and `ClearConversation` targeted at `targetAddr` only.
- `OnNodeEvent`: `QUEUED_SLOT`/`RUNNING` also clears `RunStatusFailed` (when not manual-paused) and
  re-arms the reconcile reminder.
- `WakeFailedNode`: rejects `ClearConversation` and `ManualPaused` before any RPC, calls
  `NodeController.EnqueueInterjection` first and only then publishes `RUNNING`/`ErrorMessage`/epoch —
  a rejected node wake leaves the run document untouched.
- `NotifyNodeEvent`.

### `internal/worker/runner/types.go`
- `NodeControlPlane` gains `BootstrapSessionContext`, `ListConversation`, `PostBoardMessage`;
  `SessionBootstrap` runner-local DTO.
- `LocalNodeControlPlane` implements all three over its persisted state file (local/Dapr parity).

### `internal/worker/runner/worker_runner.go`
- One bootstrap at turn start; `FormatInterleavedTimeline` into the Turn-1 prompt; `DiarySummary`
  left empty so the diary is not injected twice; `InitialUnrepliedHumanCount` propagated.
- `OutcomeWaitingHuman` fallback diary carries the asked `DecisionRequest.Question`, scrubbed by the
  execution redactor **inside** the `saveCheckpoint` closure (before persistence).
- Watermark = the checkpoint `RecoverLatestAligned` actually aligned to; the timeline keeps only
  `COMPLETE` records with a valid `FinalSHA` up to it, and `mergePendingInterjections` delivers a
  drained-but-unmirrored FIFO entry exactly once.
- QC ledger snapshot restored on every epoch (including the no-checkpoint `qc_exhausted` case).
- `refreshBoard()` at each phase boundary feeds `InitialUnrepliedHumanCount`, the QC audit context and
  the negotiation context.
- Board decision context threaded into negotiation/QC prompt builders.

### `internal/worker/runner/prompt_contract.go`
- `formatBoardDecisionContext` + read-only marker injection into
  `buildWorkNegotiationPrompt`, `buildQCNegotiationPrompt`, `buildQCRuntimeContractPrompt`.

### `internal/worker/daemon/daemon.go`
- `scrubbingNodeControlPlane` decorator (rewrites only `PostBoardMessage` text).
- `RunnerNodeExecutor.ExecuteNode` wraps `deps.ControlPlane` with that decorator.
- `runNodeTask` scrubs `outcome.DecisionRequest` before reporting.
- `WithSecretRedactor`/`secretRedactorFrom` delegate to the runner helpers so the runner can scrub the
  diary before `SaveCheckpoint` while the daemon stays the only place that builds the redactor.

### `internal/actor/run/real_node_wakeup_test.go` (new, test-only)
- Real `NodeActor` rig with no-op boundaries; proves the non-destructive recovery, the rejected node
  RPC, the manual-pause rejection and the board-message → `NotifyNodeEvent` → targeted wake path.

## 4. Complexity Notes

- No new external dependency.
- `BootstrapSessionContext` is the only new cross-actor RPC contract with draining semantics; it
  exists to make double delivery structurally impossible rather than prompt-dependent.
- `NextTimelineSeq` is per-actor to avoid a distributed counter; the repo-wide ordering guarantee is
  per node board, which is what the timeline prompt needs.

## 5. Out of Scope

REST/WebSocket handlers, `web/`, `internal/cli/`, `internal/server/`, HCL/golden, Dapr component
wiring, `docs/` beyond this spec folder.
