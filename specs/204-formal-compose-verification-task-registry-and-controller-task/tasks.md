# Tasks - Slice 204

## Phase 1 - Spec-first artifacts

- [x] T001 Write `spec.md`, `plan.md` and this dependency-ordered task list.
- [x] T002 Confirm the Slice 198 `task_registry` and `controller_task`
      templates and fixtures remain the frozen generator source.

## Phase 2 - Compose declarations

- [x] T003 Add `contracts/actors/task_registry_compose.go` with the
      deterministic `TaskActor` x `ProcessRegistryActor` declaration, typed
      wiring and reply domains.
- [x] T004 Add the compose-only `Controller` participant anchor and
      `contracts/actors/controller_task_compose.go` with the 16-action clocked
      declaration, bounds, RPC edges and consuming outbox.
- [x] T005 Compile and run `sofa-spec-gen --check` over every contract and
      compose declaration.

## Phase 3 - Formal generation and lock

- [x] T006 Generate `TaskRegistryCluster.{tla,cfg}` and
      `ControllerTask.{tla,cfg}` through `sofa-spec-gen`.
- [x] T007 Run containerized TLC over the new models and stamp the verified
      SHA-256 fingerprints and state counts into `proofs.lock.json` with
      `--verify --update-lock`.
- [x] T008 Run `scripts/verify-tla.sh` in `--check-lock` mode and confirm every
      model matches the ledger with zero drift.

## Phase 4 - Negative controls

- [x] T009 Add `verification/tla/negative_control_stage13_test.go` under
      `//go:build formal` with the late `ClaimSlot` replay control and the
      lost-`TerminalReceipt` reauthorization control.
- [x] T010 Compile `go test -tags=formal -c ./verification/tla/...` and run both
      controls against the real containerized TLC.

## Phase 5 - CI and quality gates

- [x] T011 Update `.github/workflows/formal-actor-specs.yml` to include
      `TaskActor`, `ClaimLifecycleGC`, `TaskRegistryCluster` and
      `ControllerTask` (keeping `MergeClaimTiming` in the ledger subset), and
      run the Stage 13 formal negative controls.
- [x] T012 Run `go run ./cmd/hookspurity ./nib/...`,
      `go run ./cmd/nibboundary ./nib/...`, focused tests and
      `go run ./scripts/check-go-quality.go`.
- [x] T013 Write `summary.md` and the declared summary artifact with exact
      TLC, lock and quality-gate evidence, then tick every task above.
