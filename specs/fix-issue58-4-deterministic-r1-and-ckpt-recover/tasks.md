# Tasks: Deterministic R1 Migration Start and Checkpoint Recovery

## Red

- [x] Add local-bare-repo Git tests for deterministic `R1`, conflict fallback, empty diff, and
  unauthorized path/rename filtering.
- [x] Add checkpoint recovery tests for same-epoch `P2 != C1` fast-fail, skipped re-registration, and
  cross-epoch absent/idempotent/foreign `newBranch` probes.
- [x] Add NodeActor tests for atomic migration-start/checkpoint-branch persistence and first-writer
  wins on a repeated binding.
- [x] Add runner tests for current-checkpoint priority, migration conflict prompt context, and clean
  failure when a bound start and its source commit are both unavailable.

## Green

- [x] Implement the isolated filtered three-way Git migration boundary and deterministic commit.
- [x] Implement atomic migration-start binding in NodeActor plus local/remote control-plane methods.
- [x] Implement runner migration orchestration and migration-aware base selection.
- [x] Implement same-epoch and cross-epoch checkpoint recovery fences.

## Verify

- [x] Run targeted `go test` packages.
- [x] Run `go run ./scripts/check-go-quality.go`.
- [x] Write `/.sofa/artifacts/summary.md` and complete the slice.
