# Tasks — Issue #58 Track 3d

## Red (test first)

- [x] T001 Add the real bare-repo integration fixture and failing Track 3d test covering lost Epoch 1 promotion callback, Epoch 2 take-over, late Epoch 1 replay, `W2` promotion, merge integration and cleanup.
- [x] T002 Run the new integration test, fix fixture-only defects (wrong seed-worktree handle and an inverted existence helper), and confirm the existing Track 3c production implementation satisfies the full interleaving.

## Green

- [x] T003 No production change was required: the test passes against the existing Issue #58 Track 3 candidate/promotion/merge/cleanup path.

## Refactor / Verify

- [x] T004 Refactor the test helpers (fresh per-epoch clone, real bare-to-bare replay push, managed-ref scanner) while keeping the test green.
- [x] T005 Run `go test -tags integration ./internal/actor/run -run Track3D -count=1`.
- [x] T006 Run `go run ./cmd/hookspurity ./internal/actor/...`.
- [x] T007 Run `go run ./cmd/sofa-spec-gen --spec contracts/actors/merge_spec.go --spec contracts/actors/registry_spec.go --compose contracts/actors/merge_registry_compose.go --check`.
- [x] T008 Run `go run ./scripts/check-go-quality.go`.
- [x] T009 Write `summary.md` to `/.sofa/artifacts/summary.md`.
