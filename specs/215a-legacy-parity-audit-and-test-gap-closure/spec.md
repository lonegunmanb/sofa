# Spec: Slice 215a — Legacy NodeActor Parity Audit and Test Gap Closure

## 1. Goal

Before deleting `internal/legacy/{node,worker}` in Slices 215b–215c, prove that every
legacy `NodeActor` responsibility listed in Stage 13 design Section 2.4 is covered by a
real, runnable automated test on the new architecture, and close any coverage gap found.

The eight responsibilities are:

1. Two-phase durable checkpointing and cross-machine recovery (`nib.TaskActor` + `nib/checkpoint`).
2. Task pause, cancel, resource lease claim, and compensating release (`nib.TaskActor` +
   `nib.ProcessRegistryActor` with `ClosedClaims` and pre-registered-reminder `PendingReleases`).
3. Human-question suspension (checkpoint-and-exit) and interjection draining (`nib` Decision
   Center + `TaskActor` `DECISION_ANSWERED` two-key handshake + `Runtime.Decisions()`).
4. Sidecar Ask native-session fork registration and quota/stall watchdog (`nib/session` via
   `Runtime.Sessions()`).
5. In-executor Gatekeeper self-review rework loop without changing task identity
   (`sofa/internal/worker/runner`, `sofa.worker.v1`).
6. Cross-node independent QC rejection, arbitration, and Merge rework (`sofa.RunActor` /
   `Arbitrator`, business retry with `Generation + 1`).
7. Diverge multi-candidate parallel exploration and best-candidate promotion (`sofa.RunActor`
   submitting independent `TaskSpec`s with distinct `OwnerRef.SubID`).
8. Post-gates: zero-slot control-plane Webhook Trap and taskless Human Trap (no legacy
   `TrapPoller` worker slot).

## 2. Non-Goals / Forbidden Areas

- MUST NOT delete or modify `internal/legacy/...` files (deferred to 215b–215c).
- MUST NOT change `nib` protocol semantics, actor state machines, or production scheduling
  behavior.
- MUST NOT add production test backdoors or relax `.golangci.yml` gates.
- MUST NOT leave any of the eight responsibilities mapped only to legacy tests.

## 3. Scope of Changes

| Action | Path | Scope |
| :---: | :--- | :--- |
| Create | `tests/integration/legacy_parity_audit_test.go` | `TestLegacyParityAudit` matrix proving all eight responsibilities on new architecture and asserting mapped tests exist |
| Create | `docs/stage13/215a-parity-checklist.md` | Evidence table mapping all eight Section 2.4 responsibilities to runnable new-path tests |
| Create | `specs/215a-legacy-parity-audit-and-test-gap-closure/{spec,plan,tasks}.md` | Spec-First artifacts for this slice |
| Modify | New-path test files (only where a gap is proven) | Focused gap-closure tests for the affected responsibility |

## 4. Core Contracts & Acceptance Criteria

1. Every one of the eight Section 2.4 responsibilities maps to at least one real runnable
   automated test in the new architecture; no row is empty or mapped only to legacy code.
2. The audit explicitly exercises negative/adversarial cases for each applicable surface:
   stale attempt/lease fencing, duplicate/old claim replay, two-key decision resume rejection,
   unsupported session-fork rejection, per-attempt Gatekeeper convergence, stale generation
   fencing, duplicate candidate IDs / non-succeeded candidate exclusion, and replay-fenced
   Webhook/Human traps.
3. Existing CLI/JSON/API compatibility surfaces touched by the mapped paths remain covered by
   the mapped tests (no dropped fields or flags).
4. `go test ./tests/integration/... -run TestLegacyParityAudit` passes.
5. `go run scripts/check-go-quality.go` passes.

## 5. Acceptance Evidence

- `docs/stage13/215a-parity-checklist.md` contains all eight rows with exact test function
  names and file paths.
- `tests/integration/legacy_parity_audit_test.go` contains `TestLegacyParityAudit` with one
  subtest per responsibility and verifies the mapped test symbols exist.
- `/.sofa/artifacts/summary.md` records `## Production Wiring` and `## Rerun & Compat Tests`.
