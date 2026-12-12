# Tasks — Slice 186

## Phase 1 — Investigation

- [x] T001 Read Stage 12 README, substrate extraction design, and slice 186 blueprint.
- [x] T002 Audit every `internal/worker/daemon` import and classify it as a direct nib move, a daemon-local constant, or a test-only dependency.
- [x] T003 Confirm the slice 185 executor SPI and existing nib DTOs cover the daemon's executor-facing types.
- [x] T004 Identify forbidden-area constraints for `NodeActor`, `RunActor`, `MergeActor`, and `web/**`.

## Phase 2 — Move implementation

- [x] T005 Create `nib/worker/daemon` and move daemon, sidecar client, sidecar manager, sidecar types, permissions, and exported test hook files.
- [x] T006 Rewrite every moved import to its `nib/*` equivalent.
- [x] T007 Replace the two remaining sofa schema constants with daemon-local frozen wire constants without changing values.
- [x] T008 Move the daemon unit and integration suites into `nib/worker/daemon` with nib-only imports.
- [x] T009 Adapt test-only sofa adapter usage to `nib/worker/executor` SPI fakes while preserving daemon validation, redaction, and wire-shape assertions.

## Phase 3 — Transitional facade

- [x] T010 Replace `internal/worker/daemon` implementation with real type aliases to `nib/worker/daemon`.
- [x] T011 Re-export constants and error/function values and add forwarding functions for the historical package API.
- [x] T012 Compile existing internal callers against the facade without changing actor, run, merge, CLI, or server behavior.

## Phase 4 — Verification

- [x] T013 Run targeted daemon tests and fix any import-only compile fallout.
- [x] T014 Prove `nib/worker/daemon` has no `sofa/internal`, `sofa/cmd`, or `sofa/tools` dependency.
- [x] T015 Run `go run ./cmd/nibboundary ./nib/...` with zero warnings.
- [x] T016 Run `go run ./scripts/check-go-quality.go` to green.
- [x] T017 Write `/.sofa/artifacts/summary.md` with factual verification evidence.
