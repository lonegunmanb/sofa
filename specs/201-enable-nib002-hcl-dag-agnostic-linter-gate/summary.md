# Slice 201 Summary - Enable `[NIB002]` HCL/DAG-Agnostic Linter Gate

## Delivered

- `tools/linters/nibboundary/analyzer.go` enforces `[NIB002]` alongside the untouched `[NIB001]`
  rule. It rejects `github.com/lonegunmanb/golden`, `github.com/hashicorp/hcl` and
  `github.com/zclconf/go-cty` (roots and subpackages) from every `nib/...` package, including
  `nib/internal/...` and `_test` packages. Prefix matching is path-boundary anchored, so
  `github.com/hashicorp/hclog` is not flagged.
- The diagnostic is byte-for-byte the design-doc Section 2.3 format:
  `[NIB002] nib package must remain HCL/DAG-agnostic and must not import %q | FIX: move HCL/cty schema or evaluation logic to sofa/internal/ and pass pure Go DTOs or json.RawMessage into nib/.`
- `tools/linters/nibboundary/analyzer_test.go` covers direct `golden`, `hcl/v2`, `hcl/v2/hclparse`,
  `go-cty/cty`, `go-cty/cty/json`, external `_test` packages and `nib/internal` packages, plus
  exact-message assertions, combined `[NIB001]` + `[NIB002]` reporting, and `testdata` fixtures.
- Removed the last test-only `go-cty` usage from `nib/harness/runtime/bridge_test.go`; harness
  options are built with `encoding/json`. No `nib/` package is exempted from `[NIB002]`.

## QC Rework (round 1)

### QC-001 `[BLOCKER]` S201-GIT-DEPENDENCY - repaired

- Root cause: `nib/session/previous_epoch_tools.go` executed the `git` binary (`runPreviousGit`,
  line 318) for changed files, file contents and diffs. `[NIB002]` reasons over imports, and the
  arch snapshot only matched the `github.com/go-git/go-git` prefix, so this executable dependency
  passed both gates and still violated the frozen zero-Git criterion.
- `nib/session/previous_epoch.go` now holds only the pure `PreviousEpochReference` DTO, its
  `Valid()` predicate and the four tool-name constants. It has no `os/exec`, no filesystem access
  and no Git coupling.
- All concrete handlers (changed files, file, diff, artifact listing/reading), strict path
  validation and `git` execution now live in `internal/session/previous_epoch_tools.go`.
- Those handlers are contributed through the existing
  `nibsession.WorkProtocolExtension` point (`sofaPreviousEpochWorkProtocolExtension`), so real Work
  sessions keep all four tools. `internal/session.PreviousEpochProtocolTools` stays exported, and
  the pre-existing behavioral tests (real bare/working Git repo, traversal/symlink rejection,
  absent reference) pass unchanged.
- `nib/session/git_free_guard_test.go` parses every production file in `nib/session` and fails if
  one imports `os/exec` or contains a literal `"git"` command, so the executable dependency cannot
  silently return.
- `TestWorkProtocolToolsMountsPreviousEpochExtension` proves a Work session with a valid reference
  still mounts all four tools and that a session without one does not.

### QC-002 `[SUGGESTION]` S201-GIT-DIAGNOSTIC-LABEL - repaired

- `tests/arch/nib_deps_snapshot_test.go` now separates `nib002Targets` (`golden`, `hashicorp/hcl`,
  `zclconf/go-cty`) from `gitCouplingTarget`. A Git import is reported as a Stage C architecture
  assertion violation, and `[NIB002]` remains reserved for its three fixed analyzer roots.
- The committed dependency snapshot is unchanged: only stdlib imports moved between packages and
  the snapshot filters stdlib, so no first-party or tracked external import set changed.

## Verification Evidence

- `go test ./tools/linters/nibboundary/... -count=1`: PASS.
- `go run ./cmd/nibboundary ./nib/...`: PASS, zero diagnostics.
- `go test ./nib/session ./internal/session -count=1`: PASS, including the new Git-free guard and
  the extension wiring test.
- `go test ./internal/worker/runner/... -count=1`: PASS.
- `go test ./tests/arch -run 'TestNib' -count=1`: PASS (17.3s).
- `go build ./...`: PASS. `go vet` on the touched packages: PASS.
- `golangci-lint run ./nib/session/... ./internal/session/... ./tests/arch/... ./tools/linters/nibboundary/...`:
  0 issues (`funlen <= 80`, `gocognit <= 30`, `errorlint`, `nilerr`, `noctx`, `bodyclose`,
  `durationcheck`, `nolintlint`).
- `go run ./scripts/check-go-quality.go`: PASS end-to-end (gofmt, `go vet ./...`,
  `nibboundary ./nib/...`, `golangci-lint`, and `go test ./... -count=1 -p 1`; every package `ok`).

## Isolation and Safety

- `nib/specgen/**` and `cmd/sofa-spec-gen/**` are untouched, preserving parallel slice 198 ownership.
- No `web/**` changes, no production test backdoor, no `//nolint`, and no `[NIB001]` message or
  semantic change.
- No formal/chaos build-tagged behavior changed, so host-side container/TLC execution was not
  applicable to this slice.
