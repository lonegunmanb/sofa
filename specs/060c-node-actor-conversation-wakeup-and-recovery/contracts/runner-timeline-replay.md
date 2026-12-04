# Contract: Runner Timeline Replay, Board Context and Redaction

## 1. Turn-1 prompt composition

At node execution start (`WorkerRunner.Run`):

1. `recRes, recErr := ckptMgr.RecoverLatestAligned(ctx, req.Epoch, workspaceDir, artifactsDir)`.
   On success the **watermark is `recRes.Record.Seq`** — the checkpoint recovery actually aligned the
   workspace to. `RecoverLatestAligned` deliberately falls back to an older aligned record when the
   newest complete record lost its branch SHA or its artifact snapshot, so the newest complete ordinal
   is *not* a valid watermark (it would describe a tree the agent is not standing on) and an equality
   check against it would reject a perfectly valid fallback. `recRes.DiaryPromptContext` is retained
   as the pre-060c diary fallback.
2. `bootstrap, bootErr := r.deps.ControlPlane.BootstrapSessionContext(ctx, req.Epoch)` — called
   **once**, fenced by the epoch:
   - `bootErr` wrapping `checkpoint.ErrStaleEpoch` → fail the run; the fence must never be swallowed.
   - any other `bootErr` (legacy control plane without the RPC) → keep the recovered diary fallback.
   - `bootstrap.StaleEpoch` → fail the run.
   - reject **only when `restoredCheckpointSeq > bootstrap.RestoredCheckpointSeq`** — a restored
     workspace ahead of the persisted timeline is a real divergence; a timeline ahead of the restored
     checkpoint is the normal fallback case.
3. `timeline := session.FormatInterleavedTimeline(timelineCheckpoints(records, watermark), mergePendingInterjections(conversation, pending, nextSeq), watermark)`
   - `timelineCheckpoints` keeps a record only when `Status == COMPLETE`, `FinalSHA` is a valid commit
     SHA **and** `Seq <= watermark`; pending/failed records never enter the replay.
   - `mergePendingInterjections` appends the interjections drained by the bootstrap that have no
     authoritative timeline entry, so a pre-060c FIFO entry (written before mirroring existed, or by
     `LocalNodeControlPlane.EnqueueInterjection`) is delivered exactly once instead of being cleared
     from the FIFO and dropped. Matching is **identity-based only** — a drained record is consumed
     when its id equals the identity tag carried by a non-archived `human_message` entry (chat) or by
     the `decision_response` entry of the answered card (see
     `node-conversation-rpc.md` §3.2). Text is never compared: a legacy item whose text merely equals
     an unrelated historical message must still be delivered, and a mirrored card answer must not be
     rendered twice (once by its `decision_response` entry, once as a synthesized human message).
   - `turnPrompt = appendPromptSection(initialPrompt, timeline)` for the first Work attempt;
     `DiarySummary`/`diaryForPrompt` stay empty so the timeline header appears exactly once.
4. QC ledger restore (`qcLedger.Restore(LoadQCLedgerSnapshot())`) runs on **every** epoch, not only
   when a checkpoint was recovered: the snapshot lives on the node, so a node that failed with
   `qc_exhausted` before writing its first complete checkpoint still restores its open blockers and
   gets `formatRecoveredQCPrompt(ledger)` appended to the Turn-1 prompt.
5. `InitialUnrepliedHumanCount` comes from the board snapshot (see §2).

### 1b. Every FIFO-then-mirror writer must tag its mirror

The identity-only match above is sound only if it is exhaustive: a producer that queues an item *and*
appends its timeline mirror must publish the FIFO record id as that mirror's identity tag, otherwise
the merge keeps the untagged entry **and** synthesises the drained record, rendering the same text
twice. The obligation therefore covers every writer, not just the one a particular finding named:

| Writer | Queues | Mirror | Tagged through |
|--------|--------|--------|----------------|
| `EnqueueInterjection` | chat message | `human_message` | `appendConversationEntryWithIdentityLocked(..., rec.ID, ...)` |
| `SubmitDecision` | `formatDecisionInterjection(card)` | `decision_response` | `decision:<card_id>` on both copies |
| `AdvanceForRework` | `[Rework Required] <reason>` | `human_message` | `appendConversationEntryWithIdentityLocked(..., rec.ID, ...)` |

`AdvanceForRework` previously used the plain appender and discarded the record id; a QC- or
gatekeeper-triggered rework then rendered its directive twice in the next epoch's Turn-1 prompt. A
rework directive is a system instruction, not an operator message, so mirroring it must **not**
increment `PendingUnrepliedHumanCount`. Pinned by
`TestNodeActor_ReworkInstructionMirrorCarriesTheInterjectionIdentity` and
`TestWorkerRunnerBootstrapRendersReworkDirectiveOnce` (render count exactly one, unreplied count
unchanged, and a lookalike historical `human_message` still cannot consume the record).

## 2. `InitialUnrepliedHumanCount` and phase-boundary board refresh

| Source | Field |
|--------|-------|
| `BootstrapSessionContextResp.UnrepliedHumanCount` (startup seed) | `workAttemptParams.InitialUnrepliedHumanCount` |
| `ListConversation(ctx, 0)` at each phase boundary | same field, refreshed |
| — | `session.WorkSessionConfig.InitialUnrepliedHumanCount` (already exists, 060b) |

The startup read stays the single atomic drain, but the count is **not frozen at startup**:

```
refreshBoard()  // ListConversation(ctx, 0) -> boardConversation, boardUnreplied
```

is called at the top of every `workQCLoop` iteration, immediately before `qcRound++`/`runQCRound`,
and before the QC negotiation loop. Consequences:

- A QC- or gatekeeper-triggered rework no longer reseeds the counter with the startup value, so an
  already-answered message cannot demand a second reply.
- `buildQCPrompt`/`buildWorkNegotiationPrompt`/`buildQCNegotiationPrompt` receive the *current* board
  conversation, so a human instruction posted while the epoch runs is visible to that epoch's audit.
- A `ListConversation` read error keeps the last snapshot: the bootstrap already fenced the epoch and
  a transient control-plane error must never downgrade the board to an empty history.

## 3. Diary fallback on `OutcomeWaitingHuman`

When the session ends `OutcomeWaitingHuman` and the agent did not checkpoint during the turn, the
fallback diary is built as before and then:

```
if decisionRequest != nil && strings.TrimSpace(decisionRequest.Question) != "" {
    if !containsTrimmed(pauseDiary.OpenQuestions, question) { append question }
}
if pauseReason != "" { append pause reason when OpenQuestions is still empty }
```

The fallback therefore never produces an empty `OpenQuestions` when a question was asked. The last
real diary (`lastDiary`) still wins when it already carries open questions.

**Redaction before persistence.** The generated fields (`OpenQuestions`, `Completed`) are scrubbed by
the per-task execution redactor inside the `saveCheckpoint` closure, i.e. *before*
`ckptMgr.SaveCheckpoint` writes the `NodeActor` checkpoint — not only on the returned
`outcome.DecisionRequest`. Otherwise a secret in the agent's question would be persisted, replayed in
a later epoch through the timeline, and leak even though the decision card is scrubbed.

`runner.WithSecretRedactor(ctx, r)` / `runner.SecretRedactorFromContext(ctx)` carry the redactor;
`daemon.WithSecretRedactor` delegates to them so the daemon only builds the redactor.

## 4. Board decision context (`prompt_contract.go`)

```go
func formatBoardDecisionContext(entries []session.ConversationEntry) string
```

Renders the still-open board conversation oldest-first:

- skips `Archived` entries and `rerun_divider` entries;
- includes `human_message`, `decision_request` and `decision_response`;
- labels every line with `epoch` and `timeline seq`;
- ends with the read-only marker:
  `Human decisions are authoritative and win over your own reasoning.`

Injected (read-only) into:

| Builder | Section |
|---------|---------|
| `buildWorkNegotiationPrompt` | after the blocker list, before the ledger |
| `buildQCNegotiationPrompt` | after the disputed list, before the ledger |
| `buildQCRuntimeContractPrompt` | `### Board decisions (read-only)` inside the QC system prompt |

QC sessions must **never** call `sofa_post_message`; the QC prompt states the context is read-only.

## 5. Redaction (068)

### Outbound board text

`daemon.scrubbingNodeControlPlane` wraps `runner.NodeControlPlane`, delegates every method unchanged
and rewrites only `PostBoardMessage`:

```go
func (s *scrubbingNodeControlPlane) PostBoardMessage(ctx context.Context, text string) (string, error) {
    return s.inner.PostBoardMessage(ctx, s.redactor.Scrub(text))
}
```

`RunnerNodeExecutor.ExecuteNode` installs the decorator on `deps.ControlPlane` using the redactor
built from `req.SecretKeys`, `req.ResolvedEnv`, `req.Auth` and `req.ModelProviders`.

### `DecisionRequest`

`runNodeTask` scrubs before reporting:

```go
outcome.DecisionRequest.Question = redactor.Scrub(...)
outcome.DecisionRequest.Context  = redactor.Scrub(...)
outcome.DecisionRequest.Options  = scrub each
```

so a secret can never reach the persisted `DecisionCard` or the conversation `decision_request`
entry.

## 6. Verification

- `runner_test.go`: exactly one `## Interleaved Node Timeline` header in the Turn-1 prompt, no
  `## Historical Checkpoint Diary Summary`; `InitialUnrepliedHumanCount` propagated; waiting-human
  fallback carries the question; negotiation/QC prompts contain the board summary + read-only marker.
- `runner_test.go` recovery wiring: `TestWorkerRunnerRecoveryUsesAlignedCheckpointAsTimelineWatermark`
  (fallback to an older aligned checkpoint, unfinished record excluded),
  `TestWorkerRunnerBootstrapFailureKeepsDiaryFallbackButPropagatesStaleEpoch`,
  `TestWorkerRunnerBootstrapDeliversUnmirroredPendingInterjectionOnce`,
  `TestLocalNodeControlPlaneBootstrapSessionContextFencesAndIsAtomic`.
- `runner_test.go` board freshness: `TestWorkerRunnerReworkAttemptUsesCurrentUnrepliedCount`,
  `TestWorkerRunnerQCPromptIncludesBoardMessagesPostedAfterBootstrap`.
- `runner_test.go` recovery end to end:
  `TestWorkerRunnerQCExhaustionRecoveryRestoresLedgerAndFreshQuota` — epoch 1 exhausts
  `max_qc_rounds: 1` → `FAILED`; `AdvanceEpoch(2)` + `PostHumanBoardMessage`; epoch 2 restores
  `QC-001`, runs a full fresh QC round, sees the human instruction, resolves and passes.
- `runner_test.go` / `daemon_test.go` redaction:
  `TestWorkerRunnerScrubsAutoPauseDiaryBeforeCheckpoint`,
  `TestDaemonSecretRedactorReachesRunnerCheckpointWriter`, plus the existing planted-token tests.
