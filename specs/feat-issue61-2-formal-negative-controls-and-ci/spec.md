# Feature Specification — Issue #61 Slice 2: Publication Formal Positive/Negative Controls & CI

**Feature directory**: `specs/feat-issue61-2-formal-negative-controls-and-ci/`
**Status**: Implemented
**Input**: Issue #61 Slice 2 — prove the publication TLA+ model with the real
containerised TLC, show that its safety guards are load bearing with negative
controls, and wire the publication spec into the formal actor-spec CI gate.

## 1. Summary

Slice 1 introduced `contracts/actors/publication_spec.go` and generated the
`verification/tla/generated/Publication.{tla,cfg}` model. This slice adds the
executable evidence that keeps that model honest:

- a formal positive control that runs the real `tlc2.TLC` against the generated
  module and requires exit `0`;
- two formal negative controls that mutate the generated module and require TLC
  to refute a specific safety invariant with exit `12`;
- a non-formal Tier 1 test that proves the contract parses, the expected
  invariants/properties are generated, and the exact mutation fragments used by
  the formal controls are present and change the module; and
- CI wiring that feeds `--spec contracts/actors/publication_spec.go` into the
  existing `sofa-spec-gen --verify --check-lock` gate.

## 2. User Stories

- **US-1 (P1)**: As a reviewer, I need a real TLC run over the generated
  publication model, so a passing formal proof is evidence about the shipped
  model rather than an assertion about its shape.
- **US-2 (P1)**: As a security reviewer, I need negative controls that remove the
  stale-write CAS guards and that allow a pre-confirmation Merge release, so I
  can see the safety invariants actually fail when the guards are removed.
- **US-3 (P1)**: As a CI owner, I need the publication spec included in the
  differential formal-actor-spec workflow, so a publication spec or generated
  actor change cannot bypass the TLC gate.

## 3. Model Repair Discovered by the Positive Control

The first real TLC run against the committed Slice-1 model returned **exit 12**
with two refutations. Slice 2 could not ship a meaningful positive control
without repairing them:

1. **`Inv_OpPersistedBeforeWrite`**: a `Restart` could interleave between the
   `IssuePush` single-flight Stage-0 pin and its `PushRejected` resume. The
   resume cleared `op_id`/`target_version`/`expected_old_version` and then set
   `phase = "ISSUED"`, so a write-capable phase carried no durable operation.
2. **`Inv_NoReleaseBeforeConfirmation`**: a release for `v1` followed by a later
   `v2` confirmation left the release projection (`merge_released`,
   `release_version`, counts) pointing at `v1`, so the invariant saw a released
   Merge whose version was not the current confirmed version.

The repair is part of this slice:

- `OnIssuePush` pins the finite durable identity fields (`OpID`,
  `TargetVersion`, `ExpectedOldVersion`, `Lease`) and every outcome branch
  re-checks them together with `Phase == "AUTHORIZED" && !NeedReconcile`.
- `OnAuthorizePublish` re-arms the release projection for the new operation and
  cancels the previous confirmation's release reminders.
- Operation, observation and release state is canonicalised on the transitions
  that return to `IDLE`/`UNKNOWN`; `OpEpoch` is cleared with the rest of the
  operation record.
- The unused `publication-remote-watchdog` reminder was removed. It had no
  dispatch branch and guarded no transition; keeping it only multiplied TLC
  states.
- The next candidate may be admitted/authorized only after a confirmed
  publication has released both Merge and downstream.
- Applied external re-points are restricted to phases with live CAS or
  confirmation coordinates (`AUTHORIZED`, `ISSUED`, `REMOTE`, `CONFIRMED`).
- `MaxExpectedGeneration` is `2` (the maximum reachable expected generation);
  `RemoteTip`/`ObservedTip` no longer admit the unused `none` sentinel.
- The first complete safety run then refuted
  `Live_ReleasesFollowConfirmation` through outbox backpressure: two
  publications can emit four handoffs, but the default `MaxOutbox == 3` leaves
  the fourth release permanently blocked. The publication spec now declares
  `//tla:bound MaxOutbox = 4`, the true maximum number of release emissions, so
  the release reminders can always make progress.

## 4. Functional Requirements

- **FR-001 Positive control**: `TestFormal_PublicationModelPassesSafetyAndLiveness`
  parses `contracts/actors/publication_spec.go`, generates TLA+, runs it through
  `internal/tlcrunner`, and requires `exit == 0`, a non-zero distinct-state count,
  and no reported violation.
- **FR-002 Stale-write negative control**:
  `TestFormal_PublicationNegativeControlMissingStaleWriteGuardCaughtByTLC`
  removes the `RemoteUpdate` CAS guards on the expected branch tip and expected
  remote generation, then requires TLC to refute
  `Inv_StaleWriteIsolated` with `exit == 12`.
- **FR-003 Premature-release negative control**:
  `TestFormal_PublicationNegativeControlPrematureMergeReleaseCaughtByTLC` makes
  the `ReleaseMerge` action fire on the pre-confirmation ack watchdog, then
  requires TLC to refute `Inv_NoReleaseBeforeConfirmation` with `exit == 12`.
- **FR-004 Tier 1 contract/model test**: a non-formal test in `internal/specgen`
  proves the publication contract is finding-free, generates the seven expected
  safety invariants and four expected liveness properties, is deterministic and
  LF-only, and that both negative-control mutations alter the generated TLA+ at
  the intended fragments.
- **FR-005 Shared mutations**: the Tier 1 test and the formal controls consume one
  set of mutation definitions, so the non-formal check cannot drift from the
  mutants TLC is asked to refute.
- **FR-006 CI wiring**: `.github/workflows/formal-actor-specs.yml` passes
  `--spec contracts/actors/publication_spec.go` to the existing
  `sofa-spec-gen --verify --check-lock` invocation. `internal/actor/gen/**`
  already covers `internal/actor/gen/publication/**`, so no duplicate path entry
  is added. The job timeout is raised because the publication graph is run once
  by `--verify` and again by the formal positive control.
- **FR-007 Ledger ownership**: this slice does not hand-stamp
  `verification/tla/generated/proofs.lock.json`; the host TLC run stamps the
  publication distinct-state record before the final merge to `main`.
- **FR-008 Model soundness**: the generated publication model must pass every
  configured invariant and temporal property after the repair in §3.

## 5. Non-Goals

- No server/CLI/UI wiring of `PublicationActor`.
- No change to `MergeActor`, `NodeActor`, `ProcessRegistryActor`,
  `wontonsched`, or the suspended Stage 7 Track A IM types (`082`–`093`).
- No new container runtime requirement for Tier 1 tests; formal tests skip when
  the pinned jar or a container runtime is unavailable, exactly like the
  existing formal controls.

## 6. Success Criteria

- **SC-001**: `go test ./internal/specgen -run Publication -count=1` passes.
- **SC-002**: `go test -tags formal ./internal/specgen -run TestFormal_Publication -count=1 -v`
  compiles; with the pinned jar and a container runtime it passes the positive
  control and observes exit `12` for both negative controls.
- **SC-003**: `go run ./cmd/hookspurity ./internal/actor/...` passes.
- **SC-004**: `go run ./cmd/sofa-spec-gen --spec contracts/actors/publication_spec.go --check`
  passes.
- **SC-005**: `go run ./scripts/check-go-quality.go` passes.
