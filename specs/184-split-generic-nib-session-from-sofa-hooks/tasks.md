# Tasks — Slice 184

Every task below is complete. The moved in-package suites and the unchanged
external facade suites are the TDD safety net: they failed to compile while the
package split was in progress and green once the aliases/seams landed.

## Phase 1 — Safety net and boundary proof

- [x] T001 Record `go list -f '{{join .Imports "\n"}}' ./internal/session` and identify the only forbidden edges: `internal/git` and `internal/worker/spec`.
- [x] T002 Copy the four in-package tests (`close_timeout_test.go`, `pseudo_tool_test.go`, `transport_retry_test.go`, `watchdog_cancel_test.go`) into `nib/session` so unexported-kernel coverage travels with the implementation.
- [x] T003 Keep every external `internal/session/*_test.go` suite in place as the facade/identity safety net.

## Phase 2 — Shared leaf DTOs

- [x] T004 Add `nib/spec/fallback.go` with `FallbackConfig`, `Clone`, and `DefaultMaxProtocolAttempts`.
- [x] T005 Alias `internal/worker/spec.FallbackConfig` and `DefaultMaxProtocolAttempts` to `nib/spec`.
- [x] T006 Add `nib/spec/gitignore.go` with the read/update result DTOs and action names.
- [x] T007 Alias `internal/git` gitignore DTOs/constants to `nib/spec`.

## Phase 3 — Generic `nib/session`

- [x] T008 Copy `runner.go`, `gates.go`, `watchdog.go`, `quota.go`, `recovery.go`, `remediation.go`, `diary.go`, `protocol_tools.go`, `pseudo_tool.go`, and `previous_epoch_tools.go` into `nib/session`.
- [x] T009 Rewrite imports to `nib/harness/runtime`, `nib/provider`, `nib/tool/runtime`, `nib/checkpoint`, and `nib/spec`.
- [x] T010 Replace `runner.go`'s `workerspec.FallbackConfig`/`DefaultMaxProtocolAttempts` with `nib/spec` equivalents.
- [x] T011 Remove the git-chmod path fence from generic gates and move it into `internal/session/git_chmod.go`.
- [x] T012 Replace `internal/git.IsValidCommitSHA` with a local frozen 40-lowercase-hex regex in `previous_epoch_tools.go`.
- [x] T013 Replace `internal/git.IsRemediableWorkspaceFailure` with a local `RemediableWorkspaceFailure` interface check.
- [x] T014 Move `ArbitratorEvidence`, `ArbitratorOpinion`, the verdict constants, and `ValidateArbitratorOpinion` into `nib/session/arbitration_opinion.go`.
- [x] T015 Add `nib/session/qc_ledger_types.go` with the generic QC DTOs/severity constants.
- [x] T016 Add the `nib/session.QCLedger` SPI, `QCLedgerFactory`, and `RegisterQCLedgerFactory`.

## Phase 4 — Sofa hooks and facades

- [x] T017 Add `WorkProtocolExtension`, `RegisterWorkProtocolExtension`, and the generic Git tool interfaces to `nib/session`.
- [x] T018 Register the sofa Git extension from `internal/session/git_chmod.go`, mounting `sofa_git_chmod` and `sofa_gitignore` under the original conditions.
- [x] T019 Restore the concrete `internal/session/qc_ledger.go` state machine with real DTO aliases and register its ledger factory.
- [x] T020 Keep `EvaluateDuoReview`, arbitration action types, and prompt formatters in `internal/session`; alias the moved opinion symbols.
- [x] T021 Replace every fully moved `internal/session` implementation file with real type aliases and value forwards.
- [x] T022 Keep `git_chmod.go`, `gitignore.go`, `arbitration.go`, `arbitration_prompts.go`, and `qc_ledger.go` present in `internal/session` with their sofa logic.

## Phase 5 — Verification

- [x] T023 `go build ./...` passes.
- [x] T024 `go test ./nib/session ./internal/session ./internal/worker/runner ./internal/actor/node -count=1` passes.
- [x] T025 `go list -f '{{join .Imports "\n"}}' ./nib/session` shows no `sofa/internal`, `sofa/cmd`, or `sofa/tools` import.
- [x] T026 `go run ./cmd/nibboundary ./nib/...` exits 0.
- [x] T027 `go run ./scripts/check-go-quality.go` passes (`gofmt`, `go vet ./...`, `nibboundary`, `go test ./... -count=1 -p 1`).
- [x] T028 Confirm no changes under `web/**`, `internal/actor/registry/**`, `internal/actor/gen/registry/**`, `nib/actor/registry/**`, `contracts/actors/**`, or `tools/linters/hookspurity/**`.
