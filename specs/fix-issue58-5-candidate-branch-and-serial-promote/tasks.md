# Tasks — Issue #58 Track 3c

## Red (tests first)

- [x] T001 Add `git` tests for `CandidateBranchName`, candidate ledger kind/prefix, seed validation and cleanup.
- [x] T002 Add worker runner tests proving candidate-only create-only/idempotent publication.
- [x] T003 Add NodeActor tests for exact candidate ownership and stale epoch rejection.
- [x] T004 Add RunActor promotion tests for ref-keyed serialization, lost-callback `ls-remote` convergence and publication gating.
- [x] T005 Add merge tests proving `CandidateCommitSHA` propagation and SHA mismatch rejection.

## Green

- [x] T006 Add `KindCandidateBranch`/`CandidateBranchName` and ledger prefix/kind validation.
- [x] T007 Switch NodeActor candidate registration/ownership checks and snapshots.
- [x] T008 Switch worker publication to candidate-only create-only/idempotent push.
- [x] T009 Add RunActor promotion ledger/state machine, dispatcher per-ref serialization and publication gating.
- [x] T010 Pass `CandidateCommitSHA` through RunActor → MergeActor → daemon → `ExecuteMergeCandidate` → `IntegrateCandidate`.
- [x] T011 Verify fetched candidate SHA and integrate the fetched commit in `CLIAdapter.IntegrateCandidate`.
- [x] T012 Update candidate-aware DeleteRun/diverge seed validation and cleanup.

## Refactor / Verify

- [x] T013 Refactor duplicated promotion/candidate helpers while keeping tests green.
- [x] T014 Run `gofmt`, focused tests, `go test ./... -count=1`, and `go run ./scripts/check-go-quality.go`.
