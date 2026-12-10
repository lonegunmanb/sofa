# Spec — Slice 160: `sofa_pause` protocol tool, `pauseRequested` gate, and `OutcomePaused`

**Blueprint**: `docs/stage10/160-session-sofa-pause-tool-and-pause-gate.md`
**Parent design**: `docs/stage10/cooperative-pause-design.md` (D2, D3, D4, D17, §6)
**Prerequisite**: none — pure `internal/session` domain package, zero Actor / daemon / HTTP dependency.

## Scope

Turn the already-proven "forced checkpoint" mechanism into a cooperative pause: when the run
controller asks an in-flight Work session to stop, every tool call is denied except the new
`sofa_pause` typed tool and the human-escalation tools; the Agent persists one structured diary, the
session ends with a new `OutcomePaused` status, and the controller regains control.

## User stories

### US1 — Pause gate denies every non-pause tool

While `GateControllerConfig.PauseRequested` reports true, the controller denies **all** tools except
`sofa_pause` and the existing human-escalation exemption set (`sofa_request_decision`,
`sofa_pause_for_human`, `sofa_escalate`, `sofa_post_message`) at both gate points (`PreToolUse` for
built-in/MCP tools, `WrapHostTool` for host tools).

**Acceptance**
- Pause requested → `PreToolUse("bash")` returns `Allow=false` with `DenyReason` exactly equal to the
  `pauseRequestedDenialReason` literal.
- `PauseRequested` nil or false → `PreToolUse("bash")` still `Allow=true` (backwards compatibility).
- Pause requested → `sofa_request_decision` / `sofa_pause_for_human` / `sofa_escalate` /
  `sofa_post_message` still run (never `pause requested`).
- Pause requested → `sofa_checkpoint` and `sofa_complete_work` are denied.
- Pause requested while `checkpointPending` → the denial is the pause message, never
  `checkpoint required` (the two gates must not chase each other).
- After `OutcomePaused` every further tool call hits the existing Gate 3 `round already complete`
  denial.

### US2 — `sofa_pause` typed tool

A new host tool `sofa_pause` (`session.ToolSofaPause`) accepts the same `DiaryInput` payload as
`sofa_checkpoint`, but only while the controller has requested a pause.

**Acceptance**
- Calling `sofa_pause` without a pause request returns a protocol rejection containing
  `only available after the controller requested a pause` and records no outcome.
- Valid call `{"completed":["work"],"next_steps":["continue"]}` returns `{"accepted":true}`,
  invokes `OnCheckpointRequested` exactly once, and records
  `PhaseOutcome{Status: OutcomePaused}`.
- Missing `next_steps` is rejected and records no outcome.
- A `ValidateWorkspaceForHandoff` error is reported like `sofa_checkpoint` and earns the same
  remediable-failure accounting (no outcome recorded).
- The tool is exempt from Gate 1 (`mustPauseForHuman`) so a `WaitForConfirmation` interjection
  cannot deadlock the pause.
- The tool is **not** exempt from the concurrent-tool barrier and is **not** subject to the
  unanswered-board-message hard gate (`isCompletionKind` unchanged).

### US3 — Turn loop drives the pause hand-off

`WorkSessionConfig.PauseRequested` is wired to the Work `GateController` only (QC, negotiation and
arbitration sessions are deliberately not wired — D4). When a pause is requested, `driveTurnLoop`
steers the model to `sofa_pause`.

**Acceptance**
- A pause requested after turn 1 makes turn 2's prompt exactly the pause reminder prompt.
- A pause requested before the first turn appends the pause reminder prompt to the original
  `InitialPrompt` (never replaces it).
- When a turn starts with the pause already requested and the model still hands nothing in, that turn
  counts as a protocol attempt, so an uncooperative model trips `ErrProtocolAttemptsExhausted`
  instead of burning the 1000-turn safety ceiling.
- `RunQCPhase` neither mounts `sofa_pause` nor pauses business tools.

### US4 — Pause and remediation budget interlock

A rejected `sofa_pause` must be able to unlock the tools needed to repair the workspace, exactly like
a rejected `sofa_checkpoint`, and all remediation guidance must point at `sofa_pause`.

**Acceptance**
- `RecordRemediableWorkspaceFailure` grants `RemediationGraceCalls` (10) when
  `checkpointPending || PauseRequested()`.
- Grace calls are consumed by `PreToolUse` and by non-handoff host tools (`sofa_gitignore`); the
  past-the-budget denial is exactly the pause remediation grace denial.
- The granted-grace guidance contains `sofa_pause` and does not tell the model to call
  `sofa_checkpoint again`.
- Four consecutive remediable failures escalate: the denial contains `Call sofa_request_decision`
  and `sofa_request_decision` itself stays callable.

## Forbidden areas (blueprint §1)

- `internal/worker/**`, `internal/actor/**`, `internal/sandbox/**`, `web/**` untouched.
- `sofa_checkpoint` behaviour and wording unchanged.
- No `PauseRequested` wiring for QC / negotiation / arbitration expert sessions (D4).
- `internal/third_party/wontonsched/**` untouched; no `contracts/actors/**`,
  `internal/actor/gen/{merge,registry}/**`, `verification/tla/**` changes.

## Out of scope

- `runner.StatusPaused`, daemon `pause_node` RPC, `NodeActor`/`RunActor` state machine, REST / MCP /
  CLI / Web UI surface (slices `161`–`167`).
