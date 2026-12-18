# Spec: Slice 215a — Legacy Parity Audit and Test Gap Closure

## 1. Scope

Before `internal/legacy/{node,worker}` is deleted in Slices 215b–215c, this
slice proves that every legacy `NodeActor` responsibility listed in
`docs/stage13/nib-standalone-scheduler-decoupling-design.md` §2.4 has a real,
runnable automated test against the new architecture.

This slice MUST NOT delete or modify any file under `internal/legacy/` and MUST
NOT change `nib` protocol semantics, actor contracts, HCL schemas, or legacy
behavior.

## 2. Parity Responsibilities

The eight §2.4 responsibilities are:

1. Two-phase persistent checkpoint and cross-machine recovery →
   `nib.TaskActor` (`CheckpointSeq`, `Attempt++` failover) + `nib/checkpoint`.
2. Task-level pause, cancel, resource lease request, and compensating release →
   `nib.TaskActor` + `nib.ProcessRegistryActor` (`ClosedClaims` + pre-registered
   Reminder `PendingReleases`).
3. Human-question suspension (Checkpoint-and-Exit) and interjection drain →
   `nib` Decision Center + `TaskActor` (`DECISION_ANSWERED` dual-key handshake)
   + `Runtime.Decisions()`.
4. Sidecar Ask native session fork registration and quota watchdog →
   `nib/session` (`SessionManager`, `StallWatchdog`, `Quota`) exposed through
   `Runtime.Sessions()`.
5. Executor-internal Gatekeeper self-check revision loop →
   `internal/worker/runner` `sofa.worker.v1` single-Attempt loop with unchanged
   task identity.
6. Cross-node independent QC rejection, arbitration, and Merge rework →
   `sofa.RunActor` / `Arbitrator` (`Generation + 1` new Task submission).
7. Diverge multi-candidate parallel exploration and best-candidate promotion →
   `sofa.RunActor` concurrent independent `TaskSpec`s with distinct
   `OwnerRef.SubID`s.
8. Post-gates (legacy `after_chain` / `TrapPoller` slot polling) →
   control-plane 0-slot Webhook Trap and taskless Human Trap.

## 3. Acceptance Criteria

1. `docs/stage13/215a-parity-checklist.md` maps every one of the eight
   responsibilities to real, runnable new-architecture test functions with zero
   gaps.
2. `tests/integration/legacy_parity_audit_test.go` exposes
   `TestLegacyParityAudit` which verifies all eight responsibilities against the
   new architecture and passes deterministically without external daemons.
3. Every responsibility includes applicable negative/adversarial checks:
   stale-attempt fencing, unconfirmed-release retention, wrong-key resume
   rejection, unsupported-fork/quota refusal, failed-gatekeeper retry identity,
   stale-generation rejection, candidate isolation, and zero-slot/no-Task trap
   behavior.
4. No file under `internal/legacy/` is deleted or modified.
5. `go test ./tests/integration/... -run TestLegacyParityAudit` passes and
   `go run scripts/check-go-quality.go` is green (subject to slice verification
   boundary).

## 4. Out of Scope

- Deleting `internal/legacy/...` (Slices 215b–215c).
- Changing actor protocols, TLA+ models, `nib` APIs, or `sofa` HCL schemas.
- Chaos topologies (Slices 216a–216b).
