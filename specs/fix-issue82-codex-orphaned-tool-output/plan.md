# Implementation Plan: Recover Orphaned Codex Tool Calls After Mid-Turn Interjection

**Feature Directory**: `specs/fix-issue82-codex-orphaned-tool-output/`

## Approach

1. Add failing `nib/session` unit/regression tests for the orphaned-tool-call allowlist pattern, bounded fresh-session recovery, turn-zero orphan recovery, permanent-error exclusion, and preservation of pending interjections.
2. Add failing `nib/session` gate tests proving that interjections drained while another non-host tool is in flight are recorded/emitted but not injected as unsafe hook `AdditionalContext`, and are instead delivered at the next safe boundary or recovery prompt.
3. Add failing Codex plugin tests for orphaned-tool-call classification precedence (including JSON envelopes and digit-bearing call IDs), interrupted in-flight turn settlement, and a bounded fresh-thread/session recovery cycle that succeeds once and fails cleanly at the bound.
4. Extend the Codex fake app server with an interrupted-tool + orphan-error script mode and unique thread-ID support.
5. Implement the minimal production changes:
   - Codex `errors.go`: recoverable orphaned-tool-call classification (`INTERNAL`, HTTP 400).
   - Codex `server.go`: settle interrupted turns, filter stale `turn/completed` notifications by active Codex turn ID.
   - `nib/session/recovery.go`: allowlist the orphaned-tool-call message and allow turn-zero orphan recovery while keeping other turn-zero errors non-recoverable.
   - `nib/session/gates.go`: defer hook `AdditionalContext` during concurrent non-host tool activity, track mid-turn interjections for recovery, and expose safe consumption for next prompts/recovery prompts.
   - `nib/session/runner.go` and `recovery.go`: merge deferred interjections into the next turn prompt and include pending turn interjections in the recovery system prompt.
6. Verify with targeted tests, plugin and root package tests, `go vet`, `golangci-lint`, `hookspurity`, `nibboundary`, and `scripts/check-go-quality.go`.

## Constitution Check

- **I. Spec-First Delivery**: this specification, plan, and task list precede production changes. PASS.
- **II. Strict TDD**: regression tests will be authored and observed failing before implementation. PASS.
- **III. Pure Core & Real-Dependency Boundaries**: gate/recovery logic stays in `nib/session`; Codex transport classification and turn settling stay inside the plugin. PASS.
- **IV. Runtime Enforcement Over Prompt Trust**: prevention and recovery are deterministic code paths, not prompt-only guidance. PASS.
- **V. Parity & Traceability**: the generic `nib/session` allowlist and gate change apply to all harnesses, while Codex supplies the matching provider-error classification. PASS.
- **VI. Research-First & Surgical Sizing**: the existing gate reservations, interjection drain seams, Codex hook context recording, turn/interrupt flow, and recovery loop were inspected before scoping. PASS.

## Complexity Tracking

No constitutional exception is required.
