# Research — 060c NodeActor conversation, wake-up and recovery

Every anchor below was read in the repository before scoping the tasks; no capability was guessed
and nothing already provided by `golden` was re-implemented (this slice never touches HCL/DAG/vars).

## 1. Verified anchors

### 1.1 Checkpoint record (scope for `TimelineSeq`)

| Anchor | Finding | Consequence |
|--------|---------|-------------|
| `internal/checkpoint/model.go` `CheckpointRecord` | `Seq` is the per-node 1-based checkpoint ordinal; `Clone()` copies value fields directly. | A separate repo-wide `TimelineSeq uint64` field is required; `Clone()` needed no change because the field is a value type. |
| `internal/checkpoint/checkpoint_test.go:623` | The new `TestCheckpointRecordTimelineSeqRoundTripAndClone` proves the JSON tag `timeline_seq,omitempty` and clone survival. | No store-level behaviour changed: the store keeps treating `Seq` as the ordering key. |

### 1.2 Conversation timeline (already implemented by 060b)

| Anchor | Finding | Consequence |
|--------|---------|-------------|
| `internal/session/diary.go:126` `ConversationEntry` | Already carries `Seq`, `TimelineSeq`, `Epoch`, `Kind`, `Text`, `CheckpointSeq`, `Archived`, `CardID`, `DecisionKind`, `Question`, `SelectedOption`. | 060c only had to *produce* these entries; the wire shape did not change, so `internal/server`/`web` stay untouched. |
| `internal/session/diary.go:162` `FormatInterleavedTimeline` | Renders checkpoints and conversation entries interleaved by `TimelineSeq`, skipping `Archived` entries. | The runner must feed it the *whole* history and let it filter; it must never pre-filter or re-sort. |

### 1.3 NodeActor mutation sites (where entries and sequences are produced)

| Anchor (pre-edit → current) | Finding | Consequence |
|--------|---------|-------------|
| `BeginCheckpoint` (actor.go:1464 → 1513) | Allocates `Seq` under `a.mu` then persists. | `TimelineSeq` is allocated in the same critical section, so a checkpoint can never be sealed without a timeline position. |
| `EnqueueInterjection` (actor.go:1626 → 1704) | Old code always appended to `PendingInterjections` and never looked at `state.Status` (except the `ManualPaused` pre-pause ack path). | The wake matrix is a genuine *addition*: the pre-pause branch and RUNNING FIFO behaviour are preserved verbatim, the terminal/FAILED/WAITING_HUMAN branches are new. |
| `ReportNodeOutcome` (actor.go:852 region → 896) | Creates the `DecisionCard` for `StatusWaitingHuman`; `trap_*` kinds already set `WaitForConfirmation`. | `decision_request` entries are copied from the card that is created in the same critical section, so text/options can never drift from the persisted card. |
| `SubmitDecision` (actor.go:1118) | The resume branch already does epoch++, prune, clear lease, `QUEUED_SLOT`, event ack, save, deliver, dispatch. | `prepareHumanWakeLocked` is the *same* sequence, so the two wake paths cannot diverge; no resume logic was re-implemented. |
| `OnWorkerDead` (actor.go:442) | Documented reference behaviour for a crash. | The FAILED wake mirrors it, including retaining `QCLedgerSnapshot` (only `ResetForRerun` clears the ledger). |
| `AdvanceForRework` (actor.go:634) | Appends a rework instruction to the interjection log. | It now also stamps a timeline entry so the rework instruction survives a fresh epoch replay. |
| `ResetForRerun` (actor.go:783) | `req.Reason` was structurally present but *read by nobody*; `Checkpoints`, `QCLedgerSnapshot`, pending cards were reset. | The reason is now consumed, `ClearConversation` archives instead of deleting (append-only invariant), and every pre-existing reset semantic is untouched. |

### 1.4 RunActor

| Anchor | Finding | Consequence |
|--------|---------|-------------|
| `RerunNode` cascade loop (`run_actor.go` ~3940-3970) | Every node in `resetNodes` received `Reason: req.Reason`, including unrelated downstream siblings. | Confirmed pre-existing bug: an operator note for one node leaked into every cascade sibling's timeline. Fixed by gating on `addr == targetAddr`; `ClearBaseSHA`/`forceClearBase`/`ClearInterjections`/`serializedSliceTarget` were left exactly as they were. |
| `OnNodeEvent` (`run_actor.go` ~2731) | Only `StatusQueuedSlot`/`StatusRunning` were handled, and only for `RunStatusWaitingHuman`. | A targeted FAILED node wake left the Run stuck in `RunStatusFailed`. Recovery was extended to `RunStatusFailed` (guarded by `!ManualPaused`), clearing `st.ErrorMessage` and re-arming `EnsureReconcileReminder`; a sibling that stayed FAILED still records its own failure afterwards, so it is not resurrected. |

### 1.5 Runner and daemon

| Anchor | Finding | Consequence |
|--------|---------|-------------|
| `internal/worker/runner/types.go` `NodeControlPlane` | Already hosted `BeginCheckpoint`/`DrainInterjections`/`PostMessage`-like calls in both a Dapr `ClientStub` and an in-process `LocalNodeControlPlane`. | The conversation surface was added to both, preserving constitution Principle V (local/distributed parity) without a new abstraction. |
| `worker_runner.go` diary injection | `diaryContext` was placed in the system prompt and `DiarySummary` in `WorkSessionConfig`, i.e. two diary channels. | Replaced by one `FormatInterleavedTimeline` section in the Turn-1 prompt with `DiarySummary: ""`; the test asserts exactly one timeline header across prompt+system prompt. |
| `worker_runner.go` `OutcomeWaitingHuman` fallback (~707) | The auto-checkpoint wrote a hard-coded placeholder into `OpenQuestions`. | The fallback now records `DecisionRequest.Question` (or the pause reason), so a human question is never silently dropped. |
| `internal/redact` `*Redactor.Scrub` | Per-task redactor already built by `RequestRedactor` for `068`. | Reused rather than re-implemented: the daemon wraps the control plane and scrubs `DecisionRequest` fields before `ReportNodeOutcome`. |

## 2. RED evidence captured before implementation

1. **`TimelineSeq` (checkpoint)**
   ```
   internal/checkpoint/checkpoint_test.go: unknown field TimelineSeq in struct literal of type CheckpointRecord
   ```
   Fixed by adding the field; round-trip/`Clone()`/`omitempty` then passed.

2. **Node conversation surface**
   ```
   internal/actor/node/node_test.go: undefined: node.ListConversationReq, node.PostBoardMessageReq,
   node.BootstrapSessionContextReq, node.EnqueueInterjectionReq.RunPaused, node.ResetForRerunReq.ClearConversation
   ```
   Fixed by the `types.go` surface, then by the `actor.go` implementations.

3. **Cascade `Reason` leak (genuine behavioural RED)**
   The fix was temporarily reverted (`run_actor.go` backed up, `Reason: req.Reason` restored for the
   whole loop) and the new regression test failed with the sibling receiving
   `"改用流式解析"` instead of `""`. The fix was then restored. This is real RED evidence, not an
   after-the-fact claim.

4. **RunActor wake**
   ```
   --- FAIL: TestRunActor_WakeFailedNodeRevivesOnlyTargetedNode
       expected RUNNING, actual FAILED     (before OnNodeEvent/ WakeFailedNode were implemented)
   ```

5. **Runner timeline**
   ```
   --- FAIL: TestWorkerRunnerBootstrapsInterleavedTimelineOnceWithoutDiaryDuplicate
       "## Interleaved Node Timeline" not found in first prompt
   --- FAIL: TestWorkerRunnerWaitingHumanAutoCheckpointRecordsOpenQuestion
       expected OpenQuestions to contain "Use SQLite or Postgres?"
   ```

6. **Daemon redaction**
   ```
   internal/worker/daemon/daemon_test.go: undefined: daemon.NewScrubbingNodeControlPlane
   ```
   after the tests were written; the decorator was then added.

## 3. Blueprint conflicts resolved in favour of the blueprint

The task brief paraphrased two contracts differently from
`docs/stage6/060c-node-actor-conversation-wakeup-and-recovery.md` §2. Because the blueprint is binding
("follow it verbatim"), the blueprint won and the tests were written against it:

| Subject | Brief paraphrase | Blueprint (implemented) | Why |
|---------|------------------|-------------------------|-----|
| `WAITING_HUMAN` chat wake | pending card `INVALIDATED` | pending non-trap card becomes `ANSWERED` with `AnswerText` + `AnsweredAt` set to the chat reply | The human *did* answer the question; recording the answer keeps the card auditable and still makes it unanswerable twice (`SubmitDecision` rejects non-PENDING cards). A trap card is still rejected outright. |
| `ResetForRerun` modes | `ClearConversation` → divider with reason; retained mode → reason as human message | `ClearConversation` → archive the whole timeline, drop pending interjections, reset the counter, then append `Reason` as a counted `human_message`; retained mode → `rerun_divider` first, then `Reason` as a counted `human_message` | The archive boundary already marks the restart; in both modes the operator's instruction must remain a live, unreplied constraint the agent has to act on. |
| `PostBoardMessage` | appends a `human_message` and increments the counter | it is the agent's `sofa_post_message` reply: appends `agent_reply` and resets `PendingUnrepliedHumanCount` to `0` (§3.2 of the blueprint is explicit) | The human side is `EnqueueInterjection`; the agent side settles the counter. The dead `Woke` field was removed because an agent reply never dispatches. |

## 3.1 QC round-1 repairs: observed RED evidence

Each accepted blocker was reproduced as a failing test before the fix. The observed failure is what
proves the finding was a genuine defect rather than a misreading:

| Blocker | RED failure observed | Root cause found |
|---------|----------------------|------------------|
| QC-001 recovery watermark | `a valid fallback to an older aligned checkpoint must not fail the run: worker runner: restored checkpoint seq 1 is newer than the bootstrap timeline watermark 2` (inverted guard) and the timeline replayed "unreachable work"/"unfinished work" | `BootstrapSessionContextResp.RestoredCheckpointSeq` is the newest *complete* ordinal, while `RecoverLatestAligned` intentionally falls back below it when the branch SHA or artifact snapshot is gone |
| QC-002 bootstrap message loss | pending-only message never appeared in the Turn-1 prompt | the runner consumed `bootstrap.Conversation` and ignored `bootstrap.PendingInterjections`, which both control planes had already drained from the FIFO |
| QC-003 bootstrap fence | `cp.BootstrapSessionContext(ctx, 0)` returned `nil` error and emptied the queue | `0` was treated as "unspecified" only because this was the one read-and-drain RPC; the local snapshot also read the epoch/checkpoints before taking the mutex |
| QC-004 failed-run wake | the run was already `RUNNING` with `ManualPaused` cleared after the node RPC was rejected; the QC ledger was empty afterwards | the transition was published before the node call and routed through the destructive `ResetForRerun` |
| QC-005 terminal/trap guards | `SUCCEEDED` node with `RunPaused` accepted a message and incremented `PendingUnrepliedHumanCount`; an agent reply was persisted while a trap card was pending | the terminal guard sat inside a `!paused` branch and `PostBoardMessage` only checked `isTerminalStatus` |
| QC-006 pause diary redaction | the planted token appeared verbatim in the checkpoint persisted by the control plane while the reported outcome was scrubbed | redaction was applied to the returned `DecisionRequest` only, after `SaveCheckpoint` had already stored the diary |
| QC-007 rework count / QC context | rework `complete_work` was rejected with `unanswered human board message(s) pending` after the reply was already settled, and the QC system prompt omitted a mid-epoch message | `InitialUnrepliedHumanCount` and the QC prompt conversation were frozen from the startup bootstrap |
| QC-008 recovery scenarios | (coverage gap) | the QC-exhaustion path wrote no checkpoint at all, so the ledger restore nested inside the checkpoint-recovery branch never ran for exactly the `qc_exhausted` case the blueprint requires |

Consequence of the last row: the ledger restore was hoisted out of the recovery branch. The snapshot
lives on the node, not in the workspace, so an epoch that recovered no checkpoint still owes the
human the blockers it already opened.

## 3.2 QC round-2 repairs: observed RED evidence

| Blocker | RED failure observed | Root cause found |
|---------|----------------------|------------------|
| QC-002 bootstrap message loss | a legacy FIFO-only item whose text matched an unrelated archived-free `human_message` was consumed by that entry and never delivered (`expected 2 deliveries, got 1`) | the merge consumed pending records by trimmed text, so any historical entry with the same text swallowed the item |
| QC-009 decision replayed twice | `strings.Count(prompt, "Answer: REST") == 2` — the `decision_response` entry *and* the synthetic `formatDecisionInterjection` compatibility item both rendered | `SubmitDecision` queued a FIFO item that mirrored nothing the merge could recognise; only `human_message` entries were considered |
| QC-003 zero-epoch fence | both control planes normalise a stored epoch of `0` to `1`, so `CurrentEpoch == 0` is unreachable; the guard is invariant hardening rather than a reachable bypass | `!=` alone would accept `0` against a pre-start node state |
| QC-004 failed-run wake | run flipped to `RUNNING` with the stale `"worker crashed"` text after the node refused the wake; a node-level `ManualPaused` was un-paused by the wake | the transition was hand-rolled (not shared with `OnNodeEvent`) and published before the node accepted; `RunPaused` did not reflect the run pause |
| QC-008 recovery scenarios | `TestRunActor_BoardMessageLeavesTheRunUntouchedWhenTheNodeRefusesTheWake` failed with run `RUNNING` and epoch `2` when the pause flag was temporarily dropped — proving the assertion has teeth | the cross-crash test proved single delivery but never counted renders, and the notification-path test had no negative case |
| QC-010 local checkpoint parity | with the map assignment temporarily neutered: `Should not be zero, but was 0`, and the checkpoint sorted ahead of the earlier message | the local store creates records with `TimelineSeq == 0` and only board entries were sequenced |
| QC-011 bootstrap disk failure | `persistLocked` failure returned an empty bootstrap and `"[]" should have 1 item(s), but has 0` on retry | the drain was committed to memory before the state file was written |
| QC-012 scope-lock test files | `git diff --stat 64e328c -- internal/worker/runner/qc_negotiation_test.go` printed nothing; only `run_test.go` retains a 21-line interface addition | superseded: feature-specific scaffolding was already moved into `runner_test.go` and `run_actor_test.go`; the residue is the required `NodeController` method on the existing fake |
| QC-013 scope-lock checkpoint test | with the field temporarily tagged `json:"-"`, `TestNodeActor_CheckpointTimelineSeqSurvivesStateRoundTrip` failed with `Should not be zero, but was 0` — the position is carried by the node-state JSON, not by an in-memory-only field | the TDD test for the in-scope `model.go` change had been placed in `internal/checkpoint/checkpoint_test.go`, which spec §5 excludes; it is now re-housed in the allowlisted `internal/actor/node/node_test.go` and the checkpoint package's only diff is `model.go` |
| QC-014 scope-lock run_test.go | after restoring `run_test.go` to its base content, `go vet ./internal/actor/run/` failed with `h.nodeCtrl.snapshot(runID, "worker.w2").enqueueCalls undefined (type fakeNodeRecord has no field or method enqueueCalls)` — the package no longer satisfied `run.NodeController` | the `NodeController.EnqueueInterjection` implementation had lived in `run_test.go`, which spec §5 excludes; Go allows the method on the `run_test.go`-declared fake to be defined in another file of the same package, so it and its call recording now live in the allowlisted `run_actor_test.go`, and `git diff 64e328c -- internal/actor/run/run_test.go` is empty |

## 3.3 QC round-3/4/5 repairs: observed RED evidence

Rounds 3 and 4 closed the two remaining scope-lock findings (QC-013, QC-014 — see §3.2). Round 5
reopened the same *class* of defect the earlier rounds found one call site at a time: each earlier
repair was narrowed to the single writer/entry point the finding named. The four round-5 repairs
generalise the earlier fixes to every writer that shares the mechanism.

| Blocker | RED failure observed | Root cause found |
|---------|----------------------|------------------|
| QC-015 rework instruction replayed twice | removing the `#int=` identity tag from the rework mirror made `TestWorkerRunnerBootstrapRendersReworkDirectiveOnce` report `expected 1 rendering of the rework directive, got 2` | `AdvanceForRework` pushed the directive onto the FIFO and mirrored it through the *untagged* conversation appender, discarding the FIFO record ID; the identity-only merge therefore kept the mirror **and** synthesised the drained record |
| QC-016 local board failed write mutates state | with the pre-mutation snapshot bypassed, an unwritable state path left `conv-1#int=queued-1` in the timeline with `PendingUnrepliedHumanCount == 1`, and the retry appended `conv-2#int=queued-1` (a duplicate); a failed agent reply still wrote the `agent_reply` board entry | only `BootstrapSessionContext` was transactional (QC-011); `EnqueueInterjection` and `PostBoardMessage` mutated the FIFO, timeline and counter ahead of `persistLocked` |
| QC-017 local bootstrap vs epoch advance race | with the fence read replaced by a per-call `CurrentEpoch()` and a 5 ms sleep injected before the drain, the probe printed `RED-PROBE: authoritative epoch moved mid-bootstrap 2 vs 1` in 8/8 rounds | `AdvanceEpoch` was promoted from the embedded `LocalNodeStateStore` and took only the store mutex, so it could interleave between the bootstrap's epoch comparison and its drain — the Dapr path does both inside one actor turn |
| QC-018 wake regresses the dispatched node status | making `nodeMirrorMovedSince` return `false` unconditionally turned the mirrored node status and `wake.NodeStatus` into `QUEUED_SLOT` after an authoritative `RUNNING` event had already been delivered | `WakeFailedNode` published its synthetic `QUEUED_SLOT` after the node RPC returned, and `OnNodeEvent`'s dedup only compares the *last acknowledged* epoch/status pair, so an equal-epoch synthetic status overwrote the authoritative one |

Design consequence (QC-015 + QC-016 + QC-017 + QC-018): the identity mechanism, the write
transaction, the epoch ownership lock and the fallback-publication guard are now stated as *invariants
over every writer*, not as patches to the writers a particular finding happened to name:

1. **Identity** — every FIFO-then-mirror writer must tag its mirror with the FIFO record ID
   (`EnqueueInterjection`, `SubmitDecision`, `AdvanceForRework`). `contracts/runner-timeline-replay.md` §1b.
2. **Transaction** — every `LocalNodeControlPlane` mutation snapshots the affected fields, applies the
   mutation, persists, and restores the snapshot on error. `contracts/node-conversation-rpc.md` §5.
3. **Ownership lock** — `AdvanceEpoch` and `BootstrapSessionContext` share `c.mu`, and the drain
   re-validates the epoch immediately before consuming the queue.
4. **Fallback guard** — a synthetic status publication is only allowed while the Run still mirrors the
   pre-wake epoch/status; an authoritative notification always wins. `contracts/run-node-wakeup.md` §2.3.

## 4. Deliberately out of scope

- No `internal/server`/`internal/cli`/`web/` change (060d wires the REST/WebSocket/UI surface).
- No HCL decoding, no `golden` interaction, no new block/meta handling.
- No new `//go:build integration` test: everything here is Tier 1 (no Dapr, no container, no network).
