# Implementation Plan — Issue #61 Slice 1

**Feature**: Dual-codegen Phase 2 publication & merge handoff specification,
pure domain, generated Go + TLA+.
**Spec**: `specs/feat-issue61-1-publication-spec-and-domain/spec.md`

## 1. Approach

Follow the existing Stage 9 dual-codegen pattern used by
`contracts/actors/merge_spec.go` and `internal/actor/gen/merge/`:

1. Freeze the finite publication state machine in a single Go contract file with
   `//sofa:actor`, `//tla:*`, and `//sofa:rpc` markers.
2. Generate the Dapr-style actor, control state, domain/effects interfaces, and
   TLA+ module with `sofa-spec-gen`.
3. Keep all decisions in a pure `domain` package that both the generated actor
   logic and tests exercise directly.
4. Prove the actor works on the shared `actorrt.MemHarness` without daprd, using
   a fake Git effects boundary and the in-process outbox loopback.

## 2. Contract Design

`contracts/actors/publication_spec.go` owns:

- **Control projection** `PublicationCtrl`: candidate/epoch/lease, persisted
  operation coordinates, remote tip/generation, observed reconciliation query
  result, phase, confirmation, and release counters.
- **Actions**:
  - `AdmitCandidate` — bind one candidate to epoch/worker/lease.
  - `AuthorizePublish` — persist the op record and wake `IssuePush`.
  - `IssuePush` — transition one: call the Git boundary only after persistence.
  - `RemoteUpdate` — transition two: identity + CAS tip/generation check.
  - `ObserveRemote` / `Reconcile` — mandatory remote query after an unknown
    outcome; never advances a write by itself.
  - `ReceiveAck` — transition three: confirm only against the exact accepted
    branch tip/generation.
  - `ReleaseMerge` / `ReleaseDownstream` — durable release reminders gated on
    `CONFIRMED`, emitting the confirmed version as correlation id.
  - `RemoteRepoint` — external ABA/force-push model.
  - `Restart` — durable op survives; in-memory outcome becomes unknown.
  - `GetPublicationState` — read-only projection.
- **Effects**: one slow `IssuePush` boundary.
- **Reminders**: remote watchdog, reconcile retry, ack watchdog, Merge release,
  downstream release.

Scale bounds, allowed faults, and fairness assumptions are documented in the
contract header (FR-012).

## 3. Pure Domain Design

`internal/actor/gen/publication/domain/`:

- `state.go`: seeded `State`, phase/version constants, rich audit projection.
- `logic.go`: total decision functions for every contract action.
  - `ApplyRemoteUpdate` checks the full op/epoch/lease identity before the CAS.
  - `Reconcile` recognizes a landed write only when the observed tip is the exact
    target and the observed generation is exactly `ExpectedGeneration+1`;
    otherwise it clears the op as absent so a fresh CAS can be authorized.
  - `Confirm` validates the exact remote tip/generation and restores
    `RemoteStable=true`.
  - `Repoint` increments the generation and clears stability, which is what
    makes ABA replay fail even when the old version is the tip again.
  - `ReleaseMerge`/`ReleaseDownstream` require `CONFIRMED`, validate the epoch,
    and increment their release count at most once.

`internal/actor/gen/publication/logic.go` maps the generated outcome enums onto
the pure domain verdicts. `types.go` mirrors the contract DTOs. `actor.go` wires
the effects boundary, reminder scheduler, relay publisher, and fallback loopback.

## 4. Generated Artifacts

Generated without `--verify` (host runs containerized TLC before final merge):

```bash
go run ./cmd/sofa-spec-gen \
  --spec contracts/actors/publication_spec.go \
  --go-out internal/actor/gen/publication \
  --tla-out verification/tla/generated
```

Outputs:

- `internal/actor/gen/publication/domain_iface.gen.go`
- `internal/actor/gen/publication/publication_actor.gen.go`
- `verification/tla/generated/Publication.tla`
- `verification/tla/generated/Publication.cfg`

`verification/tla/generated/proofs.lock.json` is intentionally not refreshed in
this container; the host’s `--verify` run owns the lock update.

## 5. Protocol Handoff Boundary Addition

The generated release transitions emit `PUBLICATION_TO_MERGE` and
`PUBLICATION_TO_DOWNSTREAM`. The shared outbox table previously had no rows for
either boundary, so accepted fallback delivery never cleared the durable row
(RED evidence: the same `MessageID` was delivered twice on a duplicate release).
This slice adds both boundary constants and standard settle/retry rows
(`internal/protocol/handoff.go`, `internal/protocol/table.go`) and routes the
actor’s configured boundary through `protocol.BoundaryPublicationToMerge`.

## 6. Test Strategy

- **Domain Tier 1** (`internal/actor/gen/publication/domain/logic_test.go`):
  admission binding, authorization/CAS persistence, stale identity, ABA version
  reuse, landed/absent reconciliation, confirmation/release gates, and
  stability restoration.
- **Actor Tier 1** (`internal/actor/gen/publication/publication_actor_test.go`):
  `actorrt.MemHarness` happy path, timeout → reconcile → confirm, absent outcome
  → fresh CAS, ABA + late old-epoch pushes, restart during `ISSUED`, and
  release-before-confirm / duplicate-release behaviour.
- The fake effects boundary reads the persisted envelope at call time to prove the
  operation record already exists before the Git write.

## 7. Verification Evidence

| Gate | Command | Result |
| --- | --- | --- |
| Purity | `go run ./cmd/hookspurity ./internal/actor/...` | pass |
| Spec validator | `go run ./cmd/sofa-spec-gen --spec contracts/actors/publication_spec.go --check` | pass |
| Targeted tests | `go test ./internal/actor/gen/publication/... -count=1` | pass |
| Protocol tests | `go test ./internal/protocol/... -count=1` | pass |
| Repo quality | `go run ./scripts/check-go-quality.go` | pass |

## 8. Constitution Check

- **Spec-first**: contract + specification artifacts define the slice before the
  generated implementation is accepted.
- **TDD**: domain and actor tests were authored first; genuine RED→GREEN cycles
  were captured for (a) confirmation restoring `RemoteStable`, and (b) the missing
  outbox boundary rows causing duplicate delivery of the same release row.
- **Pure domain**: no clock, transport, filesystem, or Dapr dependency.
- **Minimal scope**: no server wiring, no existing Merge/Node actor changes, no
  Stage 7 Track A coupling.
- **No re-implementation of `golden`**: not applicable to this slice; no HCL/DAG
  behaviour changed.
