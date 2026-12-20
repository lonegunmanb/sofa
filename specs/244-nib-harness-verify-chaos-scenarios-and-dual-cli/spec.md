# Slice 244 — nib Harness Verify Phase-2 Chaos Scenarios & Dual CLI

## Summary

`nib/harness/verify` currently implements phase-1 static audit (`RunStaticAudit`) and a mock LLM
server (`MockLLMServer`). This slice adds phase-2 behavioral chaos scenarios that drive the real
`nib/session` runner and TurnGate state machine against a plugin under test, plus dual CLI entry
points (`nib harness verify` and `sofa plugin verify`) with zero duplicated verification logic.

## Requirements

1. `nib/harness/verify/scenarios.go` defines the four phase-2 chaos scenarios.
2. `nib/harness/verify/verifier.go` orchestrates phase 1 (static audit) and phase 2 (four chaos
   scenarios), produces text/JSON output, and maps failures to a non-zero exit code.
3. Four scenarios (all drive the real `nib/session` runner + TurnGateMachine through a real
   `nib.harness.v2` plugin subprocess and `MockLLMServer`):
   - S1: same-batch dual concurrent read-only builtin tool calls; verifies no fabricated call IDs,
     no reordered/dropped frames, and full start/complete pairing.
   - S2: failed builtin/precheck denial immediately followed by a barrier host tool
     (`RequiresNonHostDrain: true`) in the generic `nib_verify` namespace (e.g.
     `verify_complete_task`); verifies `FlushRequest -> FlushAck` and `MODEL_STEP_STARTED`
     reconciliation do not deadlock. Zero `"sofa"` hardcoding in `nib/harness/verify`.
   - S3: read-only (`permission_mode = "read_only"`, `ReadOnlyExecDeny`) escalation interception:
     mock LLM attempts a registered `WRITE` builtin, an `EXEC` builtin, and an unregistered
     stranger tool. TurnGate must intercept all three; a plugin that locally allows an unknown
     tool without host gating must FAIL.
   - S4: mid-turn `AbortTurn` during slow tool execution; verifies the stream terminates promptly
     and `CloseSession` leaves no orphan processes.
4. CLI flags:
   - `nib harness verify <plugin-path> [--skip-llm-chaos] [--provider-type openai|anthropic] [--json]`
   - `sofa plugin verify <plugin-path>` forwards 100% to `nib/harness/verify` (no duplicated
     orchestration/flag logic beyond parsing the shared options).
5. Tests:
   - Go compliant plugin passes all phase-1 + phase-2 checks.
   - Bad plugin (locally allowing an unknown tool without host gating and/or swallowing Flush)
     is caught as FAIL, specifically in scenario 3 / barrier checks.
   - Cross-process TypeScript `nib-harness-echo` acceptance when Node.js and the built SDK are
     present (`.cmd` on Windows); tests `t.Skip` gracefully when Node is unavailable (iron rule 11).
   - Adversarial coverage: rejection/negative, duplicate/idempotency, backward compatibility of
     existing static audit behavior and `Report` formatting.

## Constraints

- Obey all 12 Stage 14 iron rules (notably funlen <= 80, gocognit <= 30, `[NIB001]`/`[NIB002]`,
  no hand-editing generated files, no `"sofa"` business tool-name hardcoding in the verifier,
  no `git` exec from `nib/`).
- `--skip-llm-chaos` runs phase-1 static audit only and still honors `--json`.
- Verifier orchestration is shared by both CLIs via `nib/harness/verify`.
