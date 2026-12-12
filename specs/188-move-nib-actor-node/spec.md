# Feature Specification — Slice 188: Move the Generic `NodeActor` into `nib/actor/node`

## Summary

Move the already-decoupled, domain-agnostic `NodeActor` implementation from
`internal/actor/node` into `nib/actor/node` so any `golden` HCL workflow host (including
`r42`) can run the distributed per-node state machine without importing any `sofa`
domain code.

The move is structural only. `internal/actor/node` keeps `SofaNodeHooks` (via
`internal/actor/node/sofahooks`) and a transitional facade of **real Go type aliases**
(`type X = nibpkg.X`) plus constant/var re-exports and forwarding function values.
`web/**`, `MergeActor` business semantics, Dapr Actor type names, wire error codes and
REST/WS/MCP/CLI JSON remain byte-for-byte compatible.

## Requirements

- **FR-001**: `nib/actor/node` hosts the full generic `NodeActor` implementation:
  `EncodeNodeActorID`/`DecodeNodeActorID`, monotonic epoch fencing, diary/interjection
  queue, checkpoint sequencing, `Decision` cards, `WAITING_HUMAN`, cooperative pause,
  `MintScopedBlobURL`, `AckOutbox`, the client stubs and the remote control-plane client.
- **FR-002**: Every import of `nib/actor/node` (including tests) resolves to `nib/...`,
  `pkg/...`, module dependencies, or the standard library. No `sofa/internal`,
  `sofa/cmd`, or `sofa/tools` import is permitted (`[NIB001]`).
- **FR-003**: `internal/actor/node` is a transitional facade of real type aliases
  (`type X = nibnode.X`), constant/var re-exports and forwarding function values. No
  `type X nibnode.X` named-type copy is introduced.
- **FR-004**: `SofaNodeHooks` and the sofa-only Git/worker-runner/worker-spec domain
  implementation stay in `internal/actor/node/sofahooks` and implement the substrate
  seam from `nib/actor/node`.
- **FR-005**: The one remaining sofa-specific behaviour inside `NodeActor` — clearing
  the one-shot arbitration flags of a persisted QC ledger snapshot on same-base rework
  — moves behind a domain seam, `NodeDomain.ResetLedgerState(raw []byte) ([]byte, error)`.
  `sofa` implements it with `internal/session.ClearQCLedgerArbitrationState`; the
  substrate default (`NoopNodeDomain`) returns the bytes unchanged. Corrupt snapshots
  remain byte-identical and never fail the RPC, exactly as before.
- **FR-006**: `NoopNodeHooks` and `NoopNodeDomain` are exported, zero-value-safe no-op
  implementations so a non-Git host can run `NodeActor` with no domain wiring.
- **FR-007**: A hook-free unit test covers the complete lifecycle
  `Start → Checkpoint → RequestDecision (WAITING_HUMAN) → SubmitDecision → DiaryMessage
  → Pause → Resume → Complete` using only `nib/...` imports.
- **FR-008**: Dapr Actor type name `NodeActor`, every wire error code and every persisted
  state JSON field stay unchanged.
- **FR-009**: `go run ./cmd/nibboundary ./nib/...` and
  `go run ./scripts/check-go-quality.go` pass.

## Non-Goals

- No change to `RunActor` internals (reserved for slices 189–190).
- No change to `web/**`, `MergeActor`, `internal/actor/gen/merge`, or TLA+ contracts.
- No change to node state transitions, intake latency, decision validation or
  `TimelineSeq` ordering.
- No cleanup of the transitional aliases (slice 191).

## Acceptance Scenarios

1. **Boundary**: `go list -deps ./nib/actor/node` contains no `sofa/internal|cmd|tools`
   package and `nibboundary ./nib/...` reports zero warnings.
2. **Facade**: `internal/actor/node` exposes every historical exported symbol through
   real aliases/forwards; the existing node suite passes unchanged.
3. **Hook-free lifecycle**: the new `nib/actor/node` test runs
   start → checkpoint → human decision → interjection → pause → resume → completion
   with `NoopNodeHooks`/`NoopNodeDomain`.
4. **Behaviour**: the repo-wide unit suite passes with `-count=1 -p 1`.
