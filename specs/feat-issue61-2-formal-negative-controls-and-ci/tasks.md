# Tasks — Issue #61 Slice 2

## Phase 1 — Spec-First artifacts

- [x] T001 Author `spec.md` with the positive control, both negative controls,
      the Tier 1 contract/model test, CI wiring, the model-repair section, and
      non-goals.
- [x] T002 Author `plan.md` documenting the shared mutations, test strategy,
      model repair, verification evidence table, and CI budget.
- [x] T003 Author this `tasks.md` before writing production tests or CI edits.

## Phase 2 — Red

- [x] T004 **(RED)** Add `internal/specgen/publication_model_test.go` using a
      shared `publicationSpecPath` plus `publicationMutation.apply` that does not
      exist yet; confirm the expected compile failure
      (`undefined: publicationSpecPath`, `undefined: publicationMutation`).
- [x] T005 **(RED)** Add `internal/specgen/formal_publication_test.go` referencing
      the same shared mutations; confirm it compiles under `-tags formal` only
      after the helper lands.

## Phase 3 — Green

- [x] T006 **(GREEN)** Add the shared publication spec path, exactly-once
      mutation definitions, and helper so the Tier 1 test compiles.
- [x] T007 Assert the contract is finding-free and declares exactly the seven
      expected safety invariants and three declared liveness properties.
- [x] T008 Assert the generated module and config contain `TypeOK`, all seven
      invariants, `Live_IssuePushProgress`, and the three declared liveness
      properties; assert LF-only and deterministic output.
- [x] T009 Assert the stale-write mutation replaces both CAS guards with `(TRUE)`
      and the premature-release mutation replaces the confirmed reminder/guard
      with the pre-confirmation ack-watchdog early-release branch.
- [x] T010 **(GREEN)** Implement the formal positive control requiring TLC exit
      `0`, a non-zero distinct-state count, and no violation.
- [x] T011 **(GREEN)** Implement the stale-write negative control requiring TLC
      exit `12` and `Invariant Inv_StaleWriteIsolated is violated`.
- [x] T012 **(GREEN)** Implement the premature-release negative control requiring
      TLC exit `12` and `Invariant Inv_NoReleaseBeforeConfirmation is violated`.

## Phase 4 — Model repair found by TLC

- [x] T013 Reproduce the positive-control failure on the Slice-1 model
      (`Inv_OpPersistedBeforeWrite` and `Inv_NoReleaseBeforeConfirmation` both
      refuted) with the pinned jar.
- [x] T014 Fence the `IssuePush` post-cut resume on the pinned operation identity
      plus `Phase == "AUTHORIZED" && !NeedReconcile`.
- [x] T015 Re-arm the release projection and cancel stale release reminders in
      `OnAuthorizePublish`; canonicalise operation/observation/release state on
      the transitions back to `IDLE`/`UNKNOWN`.
- [x] T016 Remove the unused `publication-remote-watchdog` reminder, require a
      confirmed publication to finish both releases before the next candidate,
      restrict applied re-points to phases with live CAS/confirmation
      coordinates, and tighten `MaxExpectedGeneration`/tip domains.
- [x] T017 Regenerate the Go actor and TLA+ artifacts without `--verify`; update
      the publication actor test for the removed dead reminder.

## Phase 5 — CI wiring

- [x] T018 Add `--spec contracts/actors/publication_spec.go` to the
      `sofa-spec-gen --verify --check-lock` step in
      `.github/workflows/formal-actor-specs.yml`.
- [x] T019 Confirm `internal/actor/gen/**` already covers
      `internal/actor/gen/publication/**`; do not add a duplicate path entry.
- [x] T020 Raise the formal job timeout to 120 minutes and document that the
      publication graph is verified once by `--verify` and once by the positive
      formal control.

## Phase 6 — Verification and handoff

- [x] T021 Run `go run ./cmd/sofa-spec-gen --spec contracts/actors/publication_spec.go --check`.
- [x] T022 Regenerate with
      `go run ./cmd/sofa-spec-gen --spec contracts/actors/publication_spec.go --go-out internal/actor/gen/publication --tla-out verification/tla/generated`
      (no `--verify`).
- [x] T023 Run `go test ./internal/specgen -run Publication -count=1 -v`.
- [x] T024 Run `go test ./internal/actor/gen/publication/... -count=1`.
- [x] T025 Run the formal publication positive control and both negative controls
      through the pinned TLC jar, recording exit codes, refuted invariants,
      distinct states, and wall time.
- [x] T026 Run `go test -tags formal ./internal/specgen -run TestFormal_Publication -count=1 -v`
      and record the expected skip when the host container runtime is absent.
- [x] T027 Run `go run ./cmd/hookspurity ./internal/actor/...`.
- [x] T028 Run `go run ./scripts/check-go-quality.go` and confirm it passes.
- [x] T029 Write the final concise change summary and verification evidence to
      `/.sofa/artifacts/summary.md`.

## Notes

- `verification/tla/generated/proofs.lock.json` is deliberately not hand-edited;
  the host TLC run stamps the publication record before the final merge.
- The contract repair is limited to the publication projection; no
  `MergeActor`, `NodeActor`, `ProcessRegistryActor`, `wontonsched`, or suspended
  Stage 7 Track A IM file is changed.
