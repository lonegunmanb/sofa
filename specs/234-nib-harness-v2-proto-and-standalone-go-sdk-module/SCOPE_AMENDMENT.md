# Scope Amendment — Slice 234

## Status

Accepted during QC rework for `QC-003` (`S234_OUTSIDE_BLUEPRINT_SCOPE`). This amendment explicitly records six pre-existing baseline gate repairs that are included in the Slice 234 checkpoint even though they are outside the frozen blueprint §2 file list.

## Why the Amendment Is Required

Blueprint §3.3 requires the unmodified full quality gate `go run ./scripts/check-go-quality.go` to pass with no exception. On the frozen baseline (`387f47ca`) that gate failed deterministically on six pre-existing issues unrelated to the v2 proto/SDK work. Reverting any repair makes the mandatory full gate exit non-zero, while host rules forbid creating a separate Git commit/checkpoint from this session. These minimal repairs are therefore retained and explicitly declared here as a behavior-neutral baseline scope amendment.

## Amended Files

| File | Change | Reason required by full gate |
| --- | --- | --- |
| `nib/actor/gen/task/actor.go` | `gofmt` formatting only | Root `gofmt` check failed. |
| `nib/session/watchdog_issue129_test.go` | `gofmt` formatting only | Root `gofmt` check failed. |
| `nib/actor/relay/bus.go` | Removed two stale `//nolint:nilerr` directives while preserving explanatory comments | `golangci-lint` `nolintlint` failed on unused directives. |
| `internal/git/branch_delete_test.go` | Wrapper script handles setup/query commands (`git init`, `ls-remote`) instead of sleeping on them | `TestCLIAdapterDeleteRemoteBranchesTimeoutReleasesInheritedChildPipes` timed out during setup rather than exercising the push timeout. |
| `nib/worker/sidecar_qc_round2_test.go` | Waits for the asynchronous `session_closed` publish with `require.Eventually` before asserting exactly one event | Eliminates a pre-existing timing race without weakening assertions. |
| `tests/arch/testdata/nib_dependency_snapshot.json` | Refreshed prior-slice dependency drift (`nib/tlcrunner`, `nib/turnrt`) via the snapshot updater | `TestNibDependencyGraphSnapshot` failed on baseline drift; no `nib/sdk/go` packages or imports are added to the snapshot. |

## Non-Impact Statement

- These six files are not part of the Slice 234 v2 protobuf/SDK production behavior or its acceptance surface.
- No existing test was deleted, skipped, or weakened; the changes are formatting, stale-lint cleanup, deterministic setup handling, async-event waiting, and a prior-slice snapshot refresh.
- Slice 234 production code in `nib/proto/nib/harness/v2/`, `nib/sdk/go/`, root `go.mod`/`go.sum`, and `scripts/check-go-quality.go` does not depend on these edits.

## Verification

- With all six repairs present, the unmodified full Gatekeeper command `go run ./scripts/check-go-quality.go` exits 0.
- Reverting any one repair reintroduces its corresponding full-gate failure (`gofmt`, `nolintlint`, timeout test determinism, `session_closed` race, or architecture snapshot drift).
