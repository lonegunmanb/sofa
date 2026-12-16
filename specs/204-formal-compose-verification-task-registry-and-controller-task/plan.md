# Implementation Plan - Slice 204

## Approach

1. **Spec-first artifacts.** Record the two composition models, their locked
   proof obligations, the negative controls and the CI registration before
   touching production contracts.
2. **Compile-safe compose declarations.** Add the two cluster declarations
   under `contracts/actors/` using the existing `actorspec.WireRPC` /
   `actorspec.WireOutbox` anchors. Reuse the existing
   `RegistryActorBindings` for the registry side of `TaskRegistryCluster`.
   Add binding-only types for the task-to-registry and controller/task edges so
   Go compilation anchors the edge names.
3. **Compose-only Controller participant.** `ControllerTask` needs a second
   `//sofa:actor type=Controller` participant. Because no production
   `Controller` actor exists in `nib`, add a minimal participant-only anchor
   file with only the `//sofa:actor` directive (not a `*_spec.go` standalone
   model, so `scripts/verify-tla.sh` never generates a fake `Controller`
   model). The ledger records it as an input to `ControllerTask` only.
4. **Generate and prove.** Fetch the pinned TLC jar, run `sofa-spec-gen` over
   all specs and clusters with `--verify --update-lock`, and confirm both new
   models reach real TLC proofs with positive distinct-state counts. Then run
   the default `--check-lock` mode to prove zero drift.
5. **Negative controls.** Add
   `verification/tla/negative_control_stage13_test.go` behind
   `//go:build formal`:
   - load `TaskRegistryCluster`, mutate only
     `RegistryCloseFreed`'s `closed' = closed \cup {c}` to `closed' = closed`,
     and assert TLC refutes `ClusterInv_ClosedNeverReopened` on the late replay
     path;
   - load `ControllerTask`, switch the generated `.cfg` from `Spec` to the
     module's stated `ControllerFaultySpec` so `ControllerLoseTerminalReceipt`
     fires, and assert TLC refutes
     `ClusterInv_NoDuplicateExecutionOnReauthorization` with receipt loss,
     reauthorization and a second execution in the trace.
6. **CI wiring.** Extend `.github/workflows/formal-actor-specs.yml` with the
   new specs/composes while keeping `merge_claim_timing_spec.go` in the
   `--check-lock` invocation so `CheckNoStaleRecords` sees the complete
   9-model ledger, and run the Stage 13 formal tests alongside the existing
   negative-control suite.
7. **Gates and summary.** Run focused tests, formal compilation, `hookspurity`,
   `nibboundary`, `gofmt`, `golangci-lint`, `scripts/verify-tla.sh` and
   `go run ./scripts/check-go-quality.go`; write `summary.md` and the declared
   artifact.

## Technical Design

### TaskRegistryCluster

- Participants: `task_spec.go` (`TaskActor`) and `registry_spec.go`
  (`ProcessRegistryActor`).
- Model projection: `Workers = {w1, w2}`, `Claims = {c1, c2}`; reply domains
  `ClaimSlot = {Granted}`, `ReleaseSlot = {Freed}`.
- Verified obligations (from the frozen pattern): `TypeOK`,
  `ClusterInv_UniqueLease`, `ClusterInv_ClosedNeverReopened`,
  `ClusterInv_ReleaseConsistent`, and liveness
  `ClusterLive_NoLeaseAfterCancel`.
- Negative-control mutation target: the `closed'` conjunct of
  `RegistryCloseFreed`, which is the normal-release `ClosedClaims` write.

### ControllerTask

- Participants: `controller_participant.go` (`Controller`) and
  `task_spec.go` (`TaskActor`).
- Model projection: `Tasks = {t1, t2}`, bounds `MaxTime = 8`,
  `MaxExecutions = 2`, `SubmitDeadline = 2`, `ResultHorizon = 7`, logical
  clock `Now` bounded by `MaxTime`.
- Verified obligations: `TypeOK`, `ClusterInv_NoResurrectionAfterCancel`,
  `ClusterInv_NoDuplicateExecutionOnReauthorization`.
- Negative control uses the module's stated fault model
  `ControllerLoseTerminalReceipt` / `ControllerFaultySpec`, which is excluded
  from the verified 16-action `Next`.

### Negative-control test harness

The test package lives in `verification/tla` and imports `nib/specgen` plus
`internal/tlcrunner`. It resolves the repo root, skips only if the pinned jar
or container runtime is unavailable, renders each module from
`contracts/actors`, writes the model and cfg into `t.TempDir()`, and invokes
`tlcrunner.Runner.Verify` on the same pinned image used by CI. Each assertion
checks the exit code, the exact violated invariant name, and the presence of
the expected action names in the TLC counterexample.

## Risks and Mitigations

- **Model state-space explosion.** `ControllerTask` uses the Slice 198 fixture
  bounds. Run the real TLC proof first; if the positive proof is infeasible,
  reduce only the finite model projection while preserving all 16 actions and
  both invariants (never shrink actions or weaken invariants).
- **Generated-file drift.** Never hand-edit `.tla`, `.cfg` or
  `proofs.lock.json`. Run `sofa-spec-gen --verify --update-lock` and then
  `scripts/verify-tla.sh` in `--check-lock` mode.
- **Participant anchor convention.** Keep `Controller` out of `*_spec.go` so
  the generator does not attempt a standalone `Controller` model or Go backend;
  it exists only as a `//sofa:actor` participant input to `ControllerTask`.
- **Quality gates.** Production changes are limited to small typed anchors and
  declarations; no complexity bypass or `//nolint` is needed.

## Constitution Check

- **I. Simplicity and surgical scope:** Only the two compose declarations, the
  minimal compose-only participant anchor, formal tests, generated TLA ledger
  and the formal CI workflow are changed.
- **II. Library-first:** Uses the frozen Slice 198 compose generator and
  `internal/tlcrunner`; no generator behavior is reimplemented.
- **III. Spec-first/TDD:** Spec, plan and tasks precede implementation; negative
  controls assert the expected refutations before the models are considered
  proven.
- **IV. Quality gates:** `go run ./scripts/check-go-quality.go` must pass.
- **V. No test backdoors:** No production test branch; negative controls live
  only under `//go:build formal`.
- **VI. Security/ownership:** No Git/HCL/DAG or parallel-sibling ownership is
  touched.

## Verification Commands

```bash
bash scripts/fetch-tla2tools.sh
go run ./cmd/sofa-spec-gen --verify --update-lock
bash scripts/verify-tla.sh
go test -tags=formal -c ./verification/tla/...
go test -tags=formal ./verification/tla/... -run TestFormal -count=1 -v
go test ./nib/specgen/... ./cmd/sofa-spec-gen/... -count=1
go run ./cmd/hookspurity ./nib/...
go run ./cmd/nibboundary ./nib/...
go run ./scripts/check-go-quality.go
```
