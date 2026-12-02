# Research: QC Negotiation Phase and Hard Tool Gates

## Decision: Reuse existing session and gate abstractions

**Rationale**: `GateController`, `driveTurnLoop`, `MaxProtocolAttempts`, the
SessionLauncher, and `QCLedger` already provide the required enforcement, bounded retry,
container/host parity, and audit persistence.

**Alternatives considered**: A separate negotiation runtime would duplicate host tool
interception and session persistence, increasing bypass risk.

## Decision: Validate before mutating the ledger

**Rationale**: The protocol schema rejects unknown fields, but semantic validation must
also reject missing, duplicate, closed, suggestion, or unknown IDs. Snapshot/restore
around the write phase provides an atomic fallback if a ledger write unexpectedly fails.

**Alternatives considered**: Partial appends with ad hoc compensation were rejected
because they can leave a half-recorded negotiation turn.

## Decision: Resume exact Worker/QC sessions

**Rationale**: The blueprint requires context reuse. The current launcher already persists
per-phase session stores, and the runtime exposes `ResumeSessionID`.

**Alternatives considered**: Opening a fresh conversation would force re-reading code and
lose the Worker's original reasoning context.

## Decision: Distinguish non-zero from explicitly disabled negotiation

**Rationale**: The preceding slice already parses omitted/null as `10` and explicit `0`
as `0`. The runner must branch directly on the decoded value and must not apply a
`<= 0 => default` fallback.

**Alternatives considered**: Reusing gatekeeper-style fallback logic would silently
re-enable negotiation for explicit zero and violate compatibility.

## Reference Review

The current `r42` reference uses persistent sessions with bounded protocol attempts and
host-recorded terminal tool outputs. Sofa retains that pattern while adding the stricter
per-issue ledger and negotiation-only hook enforcement required by the frozen blueprint.
