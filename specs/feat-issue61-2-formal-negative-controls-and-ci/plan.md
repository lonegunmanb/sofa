# Implementation Plan — Issue #61 Slice 2

## 1. Existing patterns reused

- `internal/specgen/formal_negative_control_test.go` provides the formal build
  tag, `requireFormalPrereqs`, `loadFormalModel`, and the jar/runtime skip
  discipline.
- `internal/specgen/formal_compose_test.go` provides the exactly-once mutation
  helper pattern and the TLC exit-code/invariant-assertion style.
- `internal/specgen/gen_tla_test.go` and `issue49_regression_test.go` provide the
  Tier 1 style for asserting generated TLA+/cfg content from the real contract.
- `cmd/sofa-spec-gen --spec ... --check` and `--tla-out` are the supported ways
  to validate and regenerate the committed publication model without `--verify`
  in this container.

## 2. Files

| File | Change |
| --- | --- |
| `contracts/actors/publication_spec.go` | Repair the two Slice-1 model defects found by the positive control and canonicalise the finite state (§3 of `spec.md`). |
| `verification/tla/generated/Publication.{tla,cfg}` | Regenerated from the repaired contract (no `--verify`). |
| `internal/actor/gen/publication/**` | Regenerated Go actor/domain interface; the publication actor test expectation for the removed dead watchdog is updated. |
| `internal/specgen/publication_mutations_test.go` | New shared publication spec path, exactly-once mutation definitions, and `apply` helper. |
| `internal/specgen/publication_model_test.go` | New non-formal Tier 1 contract/model test. |
| `internal/specgen/formal_publication_test.go` | New `//go:build formal` positive control and two negative controls using the shared mutations and real `tlcrunner`. |
| `.github/workflows/formal-actor-specs.yml` | Add `--spec contracts/actors/publication_spec.go` to the differential `--verify --check-lock` invocation and budget the larger publication graph. |
| `specs/feat-issue61-2-formal-negative-controls-and-ci/` | Spec-First artifacts. |
| `/.sofa/artifacts/summary.md` | Required execution summary and verification evidence. |

## 3. Mutation design

Both mutations edit only the generated TLA+ text in memory; the committed
artifacts are unchanged.

### 3.1 Stale-write guard removal

`OnRemoteUpdate` applied branch carries two CAS guards:

- `(state.remote_tip = state.expected_old_version)`
- `(state.remote_generation = state.expected_generation)`

A `RemoteRepoint` is modelled while the phase is `AUTHORIZED`, which moves the
remote tip and increments the generation without changing the persisted
expected CAS coordinates. After the subsequent `IssuePush` reaches `ISSUED`, the
normal model rejects the stale `RemoteUpdate`. Replacing both guards with
`(TRUE)` lets it apply, leaving `remote_generation != expected_generation + 1`
in `REMOTE`, so the config's `Inv_StaleWriteIsolated` must be refuted.

### 3.2 Premature Merge release

`ReleaseMerge` is reminder-driven and normally requires a
`publication-release-merge` reminder, which only `ReceiveAck` schedules after
confirmation. The mutant makes the first branch fire on the pre-confirmation
`publication-ack-watchdog` reminder and drops the confirmation guards, so Merge
can be released while `confirmed_version = "none"`. The config's
`Inv_NoReleaseBeforeConfirmation` must then be refuted.

## 4. Test strategy

- **RED**: add the non-formal test and formal file referencing the mutation
  helper before the helper exists; confirm the expected compile failure. A
  repeatable RED capture is documented in `tasks.md`.
- **GREEN**: implement the helper and the contract-backed assertions; the Tier 1
  test passes without any container runtime.
- **Formal**: the positive and negative controls compile under `-tags formal`.
  They skip when the pinned jar or a container runtime is missing and otherwise
  assert TLC exit `0` / `12` and the refuted invariant name.
- **Refactor**: keep one mutation definition set shared by both test tiers and
  keep all assertions fragment-exact so generator renames fail loudly.
- **Model repair**: because the first real TLC run refuted two Slice-1
  invariants, the contract is repaired before the positive control is allowed to
  pass. The repair is minimal and local to the publication projection; no other
  actor or scheduler code is touched.

## 5. Verification evidence

| Check | Command | Result |
| --- | --- | --- |
| RED Tier 1 compile failure | temporarily withhold `publication_mutations_test.go`, then `go test ./internal/specgen -run Publication -count=1` | `FAIL [build failed]` with `undefined: publicationSpecPath` / `publicationMutation` |
| Parse/validate contract | `go run ./cmd/sofa-spec-gen --spec contracts/actors/publication_spec.go --check` | pass (12 actions, 25 ctrl fields, 10 domain methods, 1 effects method) |
| Regenerate model (no `--verify`) | `go run ./cmd/sofa-spec-gen --spec contracts/actors/publication_spec.go --go-out internal/actor/gen/publication --tla-out verification/tla/generated` | pass; committed artifacts regenerated |
| Tier 1 publication test | `go test ./internal/specgen -run Publication -count=1 -v` | pass (`TestPublicationSpec_GeneratesVerifiedModelAndMutationsChangeIt`) |
| Publication actor/domain tests | `go test ./internal/actor/gen/publication/... -count=1` | pass |
| Formal test compile/skip | `go test -tags formal ./internal/specgen -run TestFormal_Publication -count=1 -v` | pass; 3 tests skip locally (`no container runtime available`) |
| First real TLC run (Slice-1 model) | pinned jar, full config | exit `12`: `Inv_OpPersistedBeforeWrite` and `Inv_NoReleaseBeforeConfirmation` refuted |
| Second real TLC run (after safety repair) | pinned jar, full config | 1,003,265 distinct states; liveness refuted `Live_ReleasesFollowConfirmation` through outbox backpressure |
| Positive TLC (repaired model) | pinned jar, `-Xmx3g -workers 6 -lncheck final` | **exit 0**, **1,161,057 distinct states**, 2,370,235,532 generated transitions, 27m06s, `Model checking completed. No error has been found.` |
| Negative control 1 (stale-write guards removed) | same pinned jar on the in-memory mutant | **exit 12**, `Invariant Inv_StaleWriteIsolated is violated`, 457 distinct states, 1.5s |
| Negative control 2 (premature Merge release) | same pinned jar on the in-memory mutant | **exit 12**, `Invariant Inv_NoReleaseBeforeConfirmation is violated`, 275 distinct states, 1.25s |
| Hook purity | `go run ./cmd/hookspurity ./internal/actor/...` | pass |
| Full quality gate | `go run ./scripts/check-go-quality.go` | pass |

## 6. Model size and CI budget

The repaired publication model is a deliberately adversarial finite graph: it
combines two candidates/epochs, ABA re-points, restarts, arbitrary reconciliation
observations and the release reminders. The positive TLC run explores roughly a
million distinct states and generates a much larger transition count because
request binders are enumerated for each state. The workflow therefore raises its job
timeout to 120 minutes: the model is verified once by `--verify` and once by the
positive formal control. The negative controls refute their invariants on a
short counter-example trace.

## 7. Risks and mitigations

- **TLC output wording drift**: assert both exit `12` and the exact generated
  invariant name, matching the existing compose negative controls.
- **Mutation fragment drift**: every replacement asserts exactly one match in
  the regenerated module, so a generator rename fails in Tier 1 before any
  container run.
- **Missing container runtime locally**: the formal tests use the same skip
  conditions as the existing formal suite; the CI workflow and host TLC perform
  the real run.
- **Large publication graph**: the workflow timeout is raised and the direct-jar
  evidence records the exact distinct-state count and wall time. The host TLC
  still owns the `proofs.lock.json` stamp.
- **Outbox backpressure**: the first complete safety run refuted
  `Live_ReleasesFollowConfirmation` because the default `MaxOutbox == 3` cannot
  hold the four handoffs two publications can emit. The spec declares
  `MaxOutbox = 4`; this is the exact emission bound, not a relaxation of the
  release gate.
- **Ledger freshness**: `Publication` is not hand-added to `proofs.lock.json`;
  the host TLC run stamps it before merge, as required by the slice brief.
