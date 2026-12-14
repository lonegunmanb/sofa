# Feature Specification: Enable the [NIB002] HCL/DAG-Agnostic Boundary Gate (Slice 201)

**Feature Branch**: `201-enable-nib002-hcl-dag-agnostic-linter-gate`
**Status**: Implemented
**Stage**: Stage 13 - Phase C (business and legacy execution stack reverse extraction)
**Depends on**: Slice 200 (`nib` relocation and zero HCL/DAG baseline)

## Problem Statement

Stage 13 requires `nib/` to become an independent worker substrate with zero HCL, zero DAG and zero
Git coupling. `[NIB001]` only blocks `nib/...` from importing `sofa/internal`, `sofa/cmd` and
`sofa/tools`; it does not stop `nib/...` from directly importing the HCL/DAG toolchain
(`github.com/lonegunmanb/golden`, `github.com/hashicorp/hcl`, `github.com/zclconf/go-cty`). Without a
static gate, HCL/cty schema or evaluation logic can silently creep back into `nib/` and re-couple the
substrate to sofa's DAG engine.

## Scope

### In Scope

1. Extend `tools/linters/nibboundary/analyzer.go` with a `[NIB002]` rule that rejects any direct
   import of `github.com/lonegunmanb/golden`, `github.com/hashicorp/hcl` or
   `github.com/zclconf/go-cty` from `nib/...`, including `nib/internal/...`, subpackages and test
   files.
2. Emit the exact diagnostic text frozen by design doc Section 2.3:
   `[NIB002] nib package must remain HCL/DAG-agnostic and must not import %q | FIX: move HCL/cty schema or evaluation logic to sofa/internal/ and pass pure Go DTOs or json.RawMessage into nib/.`
3. Add positive and negative `[NIB002]` tests in
   `tools/linters/nibboundary/analyzer_test.go`, including `testdata` fixtures for direct imports,
   `hcl/v2` and `go-cty/cty/json` subpackage imports, plus allowed stdlib/`nib/...` fixtures.
4. Keep `scripts/check-go-quality.go` running the `nibboundary` scan over `./nib/...` so both
   `[NIB001]` and `[NIB002]` are enforced by the repository quality gate.
5. Update `tests/arch/nib_deps_snapshot_test.go` to assert the Stage C clean state (zero HCL, zero
   DAG, zero Git) at both direct-import and transitive-target levels, and regenerate the committed
   dependency snapshot.
6. Remove the last test-only `go-cty` import from `nib/harness/runtime/bridge_test.go` by marshalling
   harness options with `encoding/json`; no `nib/` package is exempted from `[NIB002]`.
7. Make the zero-Git acceptance criterion real at executable level: `nib/session` keeps only the
   pure `PreviousEpochReference` DTO and tool names, while the previous-epoch changed-files, file,
   diff and artifact handlers move behind the existing sofa-side `WorkProtocolExtension`
   (`internal/session/previous_epoch_tools.go`). A nib-side guard test fails if any `nib/session`
   production file imports `os/exec` or carries a literal `git` invocation.

### Out of Scope / Forbidden Areas

- No `[NIB001]` message or semantics change.
- No exemption of any `nib/` package from `[NIB002]`.
- **Parallel sibling isolation**: do NOT touch `nib/specgen/**` or `cmd/sofa-spec-gen/**` (owned by
  parallel slice 198).
- No production test backdoors and no `//nolint` suppression of the new gate.

## Requirements

- **FR-201-1**: `nibboundary` reports `[NIB002]` for each direct import rooted at
  `github.com/lonegunmanb/golden`, `github.com/hashicorp/hcl` or `github.com/zclconf/go-cty`.
- **FR-201-2**: Prefix matching is path-boundary aware, so unrelated modules such as
  `github.com/hashicorp/hclog` are not flagged.
- **FR-201-3**: The `[NIB002]` message is byte-for-byte the design-doc format and quotes the import
  path with `%q`.
- **FR-201-4**: Allowed imports (stdlib, `nib/...`, `sofa/pkg/...`, non-HCL third-party modules) and
  non-`nib` packages remain diagnostic-free.
- **FR-201-5**: `go run ./cmd/nibboundary ./nib/...` reports zero diagnostics.
- **FR-201-6**: The architecture snapshot records a `git` tracked target and asserts every `nib`
  package has no direct or transitive HCL/DAG/Git coupling.
- **FR-201-7**: No `nib/session` production file imports `os/exec` or invokes `git`; previous-epoch
  Git operations are served by the sofa-side Work protocol extension without changing tool output.
- **FR-201-8**: The architecture assertion labels Git as a Stage C architecture violation and
  reserves `[NIB002]` for its three fixed roots (`golden`, `hashicorp/hcl`, `zclconf/go-cty`).

## Acceptance Criteria

1. `go test ./tools/linters/nibboundary/...` passes with exact expected diagnostic messages for
   both positive and negative cases.
2. `go run ./cmd/nibboundary ./nib/...` reports zero diagnostics.
3. `go test ./tests/arch -run 'TestNib'` passes against the regenerated snapshot.
4. `go run ./scripts/check-go-quality.go` passes repository-wide (gofmt, `go vet`, `nibboundary`
   including `[NIB002]`, `golangci-lint` with `funlen <= 80` and `gocognit <= 30`, and `go test`).
5. `go test ./nib/session -run TestProductionFilesNeverInvokeGit` passes, and the previous-epoch
   tool tests still pass through the sofa-side extension.
