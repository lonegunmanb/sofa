# Feature Specification — Slice 157: NodeActor arbitration decision and resume directive

**Feature directory**: `specs/157-node-actor-arbitration-decision-and-resume-directive/`
**Status**: Implemented by this slice
**Blueprint**: `docs/stage10/157-node-actor-arbitration-decision-and-resume-directive.md` §1–§3 (verbatim authority)
**Upstream**: `docs/stage10/README.md`, `docs/stage10/qc-duo-review-arbitration-design.md` §6.1
**Depends on**: slices 154, 156 (completed)
**Follow-up slice**: 158 (`WorkerRunner` arbitration resume and fast publish)

## 1. Summary

This slice turns the duo-review pause payload produced by `WorkerRunner` (slice 156) into a
first-class control-plane decision:

- `NodeActor` gains `DecisionKindArbitration = "arbitration"` and a durable
  `DecisionCard.Arbitration *ArbitrationDecisionContext` carrying the trigger round, route/split
  reason, failed criteria, QC summary, both expert opinions, the override-confirm flag and the e2
  `ResultJSON`;
- `ReportNodeOutcome` builds that card automatically when a `WAITING_HUMAN` outcome carries
  `Outcome.ArbitrationDecision`, with fixed options, `Category = "release-gate"` and
  `Tags = ["qc", "duo-review"]`, so the existing `GET /api/v1/decisions`, WebSocket fan-out and
  `TimelineSeq` decision entries keep working unchanged;
- `SubmitDecision` validates the four frozen options, persists an
  `ArbitrationResumeDirective` plus `ArbitrationCompleted = true`, marks the card `ANSWERED` and
  resumes through the ordinary new-epoch dispatch path;
- while the card is pending, free-form board chat can never answer it: `EnqueueInterjection`
  rejects with `ErrInvalidDecision` and `PostBoardMessage` rejects with `ErrInvalidState`;
- the directive and the completed flag are forwarded through `daemon.StartNodeRequest` into
  `runner.NodeExecutionRequest` for slice 158, and are cleared at the exact moments the design
  mandates (new `WAITING_HUMAN`, terminal outcome, rerun/rework) while a worker crash retry keeps
  them.

Zero new Actors, zero new HTTP routes, no `MergeActor`/`ProcessRegistryActor`/
`MCPEventJournalActor`/`wontonsched` changes. A node without an arbitrator is unaffected.

## 2. User stories

### US1 — The pause is actionable, not free text

**As** the operator **I want** a structured arbitration card with exactly the allowed actions
**so that** I cannot accidentally answer a three-party divergence with prose.

**Acceptance**
- `WAITING_HUMAN` + `ArbitrationDecision` produces `Kind = arbitration` even when a
  `DecisionRequest` is also present.
- Override-confirm cards expose `["approve_e2", "clarify_and_rework"]` with
  `Recommended = "approve_e2"`; split cards expose all four options with no recommendation.
- `Category = release-gate`, `Tags = ["qc","duo-review"]`, `Question`/`Context`/`PauseReason` are
  never empty, and `Arbitration` mirrors the runner payload field for field.

### US2 — Option validation fails closed with HTTP 400

**As** the control plane **I want** invalid arbitration submissions rejected deterministically
**so that** no option outside the protocol can ever advance a node.

**Acceptance**
- An option outside `card.Options` fails with an error wrapping both `ErrInvalidInput` and
  `ErrInvalidDecision` and the text `invalid arbitration option %q`.
- `clarify_and_rework` with blank `answer_text` fails with both sentinels and the text
  `clarify_and_rework requires non-empty answer_text`.
- `adopt_expert1` / `adopt_expert2` are rejected on an override-confirm card.
- The server already maps both sentinels to `400 Bad Request`; this slice adds no route.

### US3 — The human ruling survives until the runner consumes it

**As** the resume slice **I want** one persisted directive **so that** approve/adopt/clarify cannot
be lost, replayed or forged.

**Acceptance**
- A successful submission sets `PendingArbitrationDirective` (action, selected role/plan, human
  feedback, trigger round, e2 `ResultJSON`) and `ArbitrationCompleted = true`, marks the card
  `ANSWERED`, and bumps the epoch exactly like the existing decision resume path (no trap
  zero-slot path).
- A new `WAITING_HUMAN` outcome, a `SUCCEEDED`/`FALLBACK_TRIGGERED`/`FAILED` outcome, `ResetForRerun`
  and `AdvanceForRework` clear the directive; `ResetForRerun`/`AdvanceForRework` also clear
  `ArbitrationCompleted`; `OnWorkerDead` keeps both.
- `StartNodeRequest.ArbitrationDirective` / `ArbitrationCompleted` are populated from persisted
  state and reach `NodeExecutionRequest` unchanged.

### US4 — Board chat cannot bypass the gate

**As** the control plane **I want** the pending arbitration card to be the only legal answer path
**so that** a chat message can never silently mark the arbitration resolved.

**Acceptance**
- `EnqueueInterjection` while an arbitration card is pending fails with `ErrInvalidDecision` and
  records no interjection, epoch bump or card answer.
- `PostBoardMessage` while an arbitration card is pending returns `INVALID_STATE` and persists
  nothing.
- `answerPendingCardsWithMessageLocked` never settles an arbitration card.

## 3. Non-goals

- No `WorkerRunner` consumption of the directive (slice 158).
- No Vue changes (slice 159).
- No change to `DecisionCard` category/tag enums, no new REST endpoint, no new Actor.
