# Issue #134 — `revise_triage` v3 Enhancements

## Summary

Enhance the stateless `revise_triage` QC downgrade judge (introduced in Issue #132) with four targeted improvements while preserving the existing `ReviseTriageAssessment` JSON schema and fail-open behavior.

## Requirements

1. **Prior-Round QC Ledger Context (`<untrusted_prior_qc_rounds>`)**
   - On QC Round >= 2, collect a compact summary of prior rounds in the current epoch containing round number, open IDs, closed/resolved IDs, triage-downgraded IDs, and a concise summary of newly opened issues.
   - Bound the summary to ~4 KiB, scrub it with `nib/redact`, and fence it in `<untrusted_prior_qc_rounds>` with closing-tag escaping.
   - Omit the section on Round 1 or when empty.
   - Update the rubric to downgrade to `nit` when:
     - (a) a new blocker creates a Catch-22 contradiction with QC's own earlier-round mandate, or
     - (b) on `round >= 3` with passing gatekeepers, QC raises contrived/hypothetical preconditions (goalpost-moving) rather than a concrete spec violation or regression.

2. **Generic Blast-Radius Tiering + Optional `qc.revise_triage.guidance`**
   - Add repo-agnostic built-in rubric guidance to distinguish production runtime/service code from local developer scripts, installers, build/CI helpers, test fixtures, and documentation: unless explicitly required by the task goal/blueprint, do not uphold multi-tenant concurrency races or production credential-scrubbing blockers on local dev tooling/tests.
   - Add optional string HCL attribute `guidance` to `qc.revise_triage {}` across `internal/worker/spec`, `internal/planner`, `internal/applyeval`, `internal/diverge`, `internal/worker/runner`, `internal/actor/run`, and `docs/hcl-contract.md`.
   - When non-empty, trim it, redact it, cap it to ~4 KiB, and inject it into the triage prompt as `<operator_triage_guidance>`.
   - Support omitted/null/blank values as empty for full legacy-plan compatibility; reject non-string values in Plan/Apply decoding.

3. **Anti-Resurrection Guard**
   - Accumulate triage-downgraded issue records (`id`, `code`, `path`, `reason`) across rounds within the current epoch from the QC ledger.
   - Inject a binding anti-resurrection notice into subsequent QC round prompts stating the issue was adjudicated as non-blocking `nit` by `revise_triage` and MUST NOT be re-escalated to `blocker` under the same or a new ID.

4. **Scope-Approval Deadlock Fast-Path**
   - When QC raises a scope-boundary blocker alongside a functional blocker, guide the worker in rework feedback and static QC contracts to immediately emit a `request_decision` card (`session.ToolSofaRequestDecision`) for operator scope approval instead of burning additional QC rounds debating scope.

5. **Compatibility**
   - Existing `revise_triage` JSON response schema (`decisions[].issue_id`, `decision`, `rationale`) and fail-open behavior remain unchanged.

## QC Rework Repairs

- **Round-aware prior-round history**: `QCIssue` records the resolution round (`resolved_round`); prior-round rows are reconstructed as of each round, so a later closure never rewrites an earlier round's status and a round-1 triage downgrade is preserved. Legacy snapshots without resolution-round metadata remain explicitly supported.
- **Redaction before normalization/truncation**: all prior-round issue fields and current blocker summaries are scrubbed with the run redactor before whitespace normalization, 160-byte clipping, and 4 KiB round selection, preventing credential prefixes from surviving across a clip boundary.
- **Scope approval during negotiation**: the default QC revision negotiation mounts `sofa_request_decision` alongside `sofa_qc_respond_review`, and both negotiation prompts instruct Work to request operator scope approval immediately on scope-boundary blockers; `OutcomeWaitingHuman` pauses the node with a decision request and preserves the edit lock/negotiation ledger.
- **Fresh arbitration QC binding rulings**: the same-epoch fresh QC prompt retains only the binding anti-resurrection notice for triage-downgraded issues while remaining stateless and excluding superseded blockers and prior QC arguments.
- **Literal guidance export**: `sofa diverge` renders `guidance` with HCL literal string encoding, escaping `${`/`%{` so literal template markers round-trip through export and reapply.
- **Guidance sensitivity propagation**: `GuidanceSensitive` is carried from HCL decoding through `.sofaplan` encoding, Apply decoding, plan display (`<sensitive>`), and dynamic shard export (`self.qc.revise_triage.guidance # sensitive`) without exposing the value in human-facing output; omitted guidance remains compatible.
- **Dynamic worker sensitivity preservation**: object-to-HCL materialization for `dynamic_worker` / `serialized_worker` elements strips only top-level marks so nested `qc.revise_triage.guidance` sensitivity marks survive synthesized block decoding, plan-backed `EvalDynamicWorkerList`, and `sofa diverge` export/reapply without emitting the confidential value as a plain literal.

## Out of Scope

- New actor state or scheduler changes.
- Any change to `revise_triage` response parsing semantics or validation rules.
