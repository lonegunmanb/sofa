# Feature Specification — Issue #61 Slice 3: Production Publication Wiring & Bare-Repo E2E

**Feature directory**: `specs/feat-issue61-3-prod-wiring-and-bare-repo-e2e/`
**Status**: Implemented
**Input**: Issue #61 Slice 3 — wire the generated `Publication` state machine into the
production Go entrypoints, verify the Merge candidate version, and prove the handoff
against a controllable Git fault injector and a real temporary bare repository.

## 1. Summary

Slices 1 and 2 delivered the `Publication` contract, pure domain, generated Go/TLA+
actor, and formal controls. This slice is the production cut-over:

- a narrow hand-written adapter under `internal/actor/gen/publication/` performs only
  Git reads/writes, state persistence, and outbox delivery;
- every publication decision (candidate admission, epoch/lease checks, authorization,
  issue, remote update, acknowledgement, reconciliation, and Merge/downstream release)
  is delegated to the generated `PublicationActor`;
- `RunActor` records a successful worker branch as a pending publication and exposes it
  to Merge and downstream nodes only after confirmation;
- the confirmed commit SHA travels to Merge as `CandidateCommitSHA`, and Merge rejects a
  fetched candidate whose SHA differs from that expectation.

## 2. User Stories

- **US-1 (P1)**: As an operator, I need downstream work and Merge to observe a shared
  branch only after the Publication state machine confirms the exact tip, so a stale
  execution can never release work.
- **US-2 (P1)**: As a platform engineer, I need an interrupted publication to be resumed
  from durable actor state after a control-plane restart, without duplicate releases.
- **US-3 (P1)**: As a reviewer, I need Merge to integrate exactly the commit the control
  plane confirmed, so a late or re-pointed branch cannot slip a different version in.

## 3. Functional Requirements

- **FR-001 Thin adapter**: The hand-written production adapter may read/write Git, persist
  state, and deliver messages. It must not implement publication decisions; those are
  calls into the generated actor.
- **FR-002 Production mapping**: The adapter maps a real worker branch/commit/epoch to the
  bounded model coordinates (`v1`/epoch 1/`w1`/`l1` and `v2`/epoch 2/`w2`/`l2`) and maps
  modeled versions back to concrete commit SHAs.
- **FR-003 Confirmation gate**: A successful worker-like node with a work branch and commit
  produces a durable pending publication. Merge candidate collection and downstream
  dependency satisfaction remain closed until the generated actor confirms and releases.
- **FR-004 Confirmed SHA to Merge**: Enqueue requests carry `CandidateCommitSHA`, derived
  only from the confirmed publication (or the node commit when publication is disabled).
- **FR-005 Restart/resume**: A publication left in `UNKNOWN`/`ISSUED`/`REMOTE` survives an
  actor rebuild through the scoped state store and is resumed by the next reconcile once
  the remote is readable.
- **FR-006 Idempotent release callbacks**: Duplicate `OnPublicationConfirmed` /
  `OnPublicationReleased` notifications and duplicate reconcile passes never enqueue the
  same Merge candidate or release downstream twice.
- **FR-007 Merge version verification**: Merge fetches the candidate once, compares the
  fetched SHA with `CandidateCommitSHA`, integrates using that same fetched object, and
  aborts with a clear expected-vs-actual error on mismatch.
- **FR-008 Stale execution isolation**: Once `v2` is confirmed, a late epoch-1 `v1` report
  or push cannot confirm publication, move the shared branch, or release anything.
- **FR-009 Bare-repo evidence**: A real temporary bare Git repository test proves the final
  shared `work_branch` tip is `v2` and the commit integrated by Merge is `v2`.

## 4. Non-Goals

- No suspended Stage 7 Track A (`082`–`093`) IM code or types.
- No changes to `wontonsched`, `NodeActor`, `ProcessRegistryActor`, or the formal model.
- No new publication model bounds; the adapter is explicitly limited to the two modeled
  candidate versions.

## 5. Acceptance Scenarios

- **A**: `v2` confirmed; a late epoch-1 `v1` report and a stale push are rejected and the
  remote stays on `v2`; no Merge/downstream release occurs.
- **B**: Git already carries `v2`, the confirmation read is lost, `RunActor` restarts;
  once the remote becomes readable the next reconcile confirms `v2`, and duplicate
  callbacks do not enqueue Merge twice.
- **C**: Publication confirms `v2` but Merge fetches `v1`; Merge aborts with an expected
  vs actual SHA mismatch.
