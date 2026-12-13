# Implementation Plan: Recover Stale Codex Tool Reservations

**Feature Directory**: `specs/fix-issue74-codex-inflight-reservation/`

## Approach

1. Add a failing bridge test for the defensive `PostToolUseFailure` payload and a server test for approved tools left outstanding when a turn completes.
2. Add a failing runtime bridge test where a pre-approved call produces only a `tool_execution_complete` event.
3. Add the smallest Codex lifecycle accounting needed to record approved calls and synthesize missing completion notifications (the bundled Codex 0.174.0 only supports the `PreToolUse`/`PostToolUse` hooks).
4. Reconcile tool completion events through the runtime post-use hook before forwarding them to consumers, without ever shadowing a real `PostToolUse` outcome (so quota rollback still applies).
5. Extend the stale-concurrency handoff rejection with deterministic plain-text turn reset guidance.
6. Run targeted package tests, formatting, vet, the repository quality script, and security checks.

## Constitution Check

- **I. Spec-First Delivery**: this specification, plan, and task list precede production changes. PASS.
- **II. Strict TDD**: regression tests will be observed failing before implementation. PASS.
- **III. Pure Core & Real-Dependency Boundaries**: reconciliation stays at the pure runtime/session boundary; Codex transport behavior stays inside the plugin. PASS.
- **IV. Runtime Enforcement Over Prompt Trust**: reservations are corrected by deterministic lifecycle accounting, not prompts alone. PASS.
- **V. Parity & Traceability**: the runtime fix applies to every harness, while Codex receives the required local pairing fix. PASS.
- **VI. Research-First & Surgical Sizing**: the existing event stream, hook protocol, gate maps, and Stage 9 Codex blueprint were inspected before scoping. PASS.

## Complexity Tracking

No constitutional exception is required.
