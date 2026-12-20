# Issue 135 — Inject Operator Board Messages into `revise_triage`

## Problem

`revise_triage` receives `<untrusted_prior_decisions>`, `<operator_triage_guidance>`, and
`<untrusted_prior_qc_rounds>`, but it never sees operator board messages posted through
`POST /api/v1/runs/{run_id}/nodes/{node_addr}/messages` with `target: "both"` or `target: "qc"`.
When an operator waives a finding on the node board and QC still files or re-files it as a
`blocker`, the triage reviewer cannot enforce the operator's ruling.

## Requirements

1. **Collect operator-authored board messages**
   - Collect entries from the node board conversation for the current epoch whose
     `Kind == ConversationKindHumanMessage`, whose target reaches QC (`both` or `qc`,
     case-insensitive via `session.InterjectionTargetIncludesRole`), and whose source is
     not MCP-authored (`Source.EffectiveKind() != CallerKindMCP`).
   - Exclude agent replies, decision requests/responses, rerun dividers, archived entries,
     MCP-authored guidance, entries from other epochs, and messages targeting `worker` only.
   - Preserve chronological order (oldest first). When total size exceeds 4 KiB, keep the
     newest messages so the latest operator ruling is never truncated away.
   - Scrub secrets (`SecretRedactorFromContext`) **before** truncation to
     `reviseTriageOperatorBoardMessagesMaxBytes = 4 << 10`, truncating on valid UTF-8 rune
     boundaries.
   - Escape `</operator_board_messages` (case-insensitive) in addition to existing closing
     tags so a board message cannot terminate its own fence.
   - Fail open: fetch failures or absent control-plane wiring log cleanly and omit the
     section without blocking `revise_triage`.

2. **Prompt injection (`BuildReviseTriagePrompt`)**
   - Add `OperatorBoardMessages string` to `ReviseTriagePromptInput`.
   - Render `<operator_board_messages>...</operator_board_messages>` only when non-empty
     after trimming; omit completely otherwise.
   - Add a binding-operator-waiver rule to the existing rubric (keeping all existing rules):
     any QC blocker explicitly waived or downgraded to `nit` by the operator on the node
     board MUST be downgraded to `downgrade_to_nit`, even if QC re-files it under a new ID.

3. **Production wiring**
   - Wire operator board messages in `buildReviseTriageInput` from the node control plane's
     `ListConversation`; when no control plane is wired, omit the section fail-open.
   - Preserve normalized caller provenance (`Source`, including MCP) when runtime board deliveries
     are mirrored into the local conversation timeline so MCP-authored guidance is never rendered
     as a binding operator ruling.
   - Synchronize pending runtime board deliveries into the attempt-local mirror before taking the
     triage `ListConversation` snapshot without consuming their per-role delivery obligations, so
     an operator post accepted after QC's last drain is still visible to `revise_triage`.
   - Measure the newest-first 4 KiB selection using the final escaped byte cost, preserving
     chronological output without a second prefix cut that could evict the latest waiver.
   - Carry `SourceKind` and `SourceClientName` across the standalone executor `DrainDecisions`
     gRPC boundary (`proto/nib/executor/v1/executor.proto`, generated Go bindings, process runtime
     adapter, and `cmd/sofa-executor` client) so MCP provenance survives remote transport.

## Non-Goals

- No HCL schema, `.sofaplan`, WebUI, TLA+, or `nib/actor` changes.
- Do not weaken or remove existing triage rubric rules.

## Adversarial Test Matrix

- Operator `both` / `qc` included; `worker` excluded; agent/MCP/QCLedger kinds excluded.
- Empty/whitespace input omits the section.
- Secret spanning the 4 KiB truncation boundary is scrubbed before truncation (no prefix leak).
- Multi-byte UTF-8 at the boundary stays valid and `len <= 4096`.
- Mixed-case `</Operator_Board_Messages>` and `</untrusted_qc_issues>` are escaped.
- Latest message preserved when older messages exceed the 4 KiB budget.
- Fetch error fails open and omits the section.
- End-to-end `runReviseTriageGate` flows operator board messages into the rendered prompt and rubric.
- Runtime-delivered MCP board post retains `mcp` provenance in the local mirror and is excluded from
  `operator_board_messages` while human runtime posts are included.
- Operator post accepted after the last QC drain is visible in the triage snapshot and remains
  deliverable to QC exactly once.
- Escaping expansion on an older board post cannot evict the latest short waiver from the prompt.
- MCP and human source provenance survives real `DrainDecisions` gRPC transport through the
  process runtime and `cmd/sofa-executor` client, excluding MCP guidance from triage while keeping
  human waivers binding.
