# Plan: Gate 2 human-escalation exemption (Issue #39)

**Feature Directory**: `specs/fix-issue39-gate2-human-tools/`

## Approach

1. Add one unexported predicate in `internal/session/gates.go`,
   `isExemptFromCheckpointGate(toolName string) bool`, matching exactly
   `ToolSofaRequestDecision`, `ToolSofaPauseForHuman`, `ToolSofaEscalate`, `ToolSofaPostMessage`
   (trimmed comparison, consistent with the other gate helpers).
2. Use it in the two Gate 2 guards:
   - `PreToolUse`: allow when `!checkpointPending || toolName == ToolSofaCheckpoint || isExemptFromCheckpointGate(toolName)`.
   - `WrapHostTool`: allow when `!checkpointPending || kind == HostToolCheckpoint || isExemptFromCheckpointGate(toolName)`.
3. Leave every other gate call order untouched: Gate 3 → Gate 2 → Gate 1 → board gate → Barrier →
   Gate 4, so escalation tools still respect round completion, human pause (which already allows
   pause/post-message and read-only tools), and quota.
4. Tests (Red first) in `internal/session/gates_test.go` (`package session_test`) drive the real
   `WorkProtocolTools` handlers through a controller forced into `checkpointPending` by
   `CheckpointToolCalls: 1`:
   - mutating built-ins (`bash`, `edit`, `write`) denied by `PreToolUse`, escalation tool names
     allowed by `PreToolUse`;
   - `sofa_complete_work` denied through `WrapHostTool`;
   - each escalation tool succeeds through `WrapHostTool` while the checkpoint is still pending.
- one runner-level regression in `internal/session/session_test.go` reproduces the stuck-checkpoint
  dead loop and proves the run ends `waiting_human` with the mutating/completion tools still locked.

## Risks & mitigations

- **Escalation bypass of the checkpoint contract**: the Agent can only end the round with a human
  handoff; the checkpoint stays pending, and the next epoch still starts checkpoint-locked. No
  workspace mutation is unlocked.
- **Custom terminate masquerading as an escalation tool**: the predicate matches exact protocol tool
  names only; custom terminate tools keep their own names and stay blocked.

## Verification

- `go test ./internal/session/... -count=1`
- `go run ./scripts/check-go-quality.go`
