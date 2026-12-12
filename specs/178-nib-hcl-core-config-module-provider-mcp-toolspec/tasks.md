# Tasks — Slice 178: Domain-agnostic HCL core extraction

TDD order: new brand-aware config behavior gets failing tests first; pure package moves carry their
existing tests with them so no behavior can silently change. All tasks are complete and verified.

## Phase 1 — Red: brand-aware configuration tests

- [x] T001 Add `TestNewBaseConfigWithBrandUsesBrandDSLAndEnvPrefix` to `nib/config/base_test.go`,
      asserting `r42` (`AppName: "r42"`, `EnvVarPrefix: "R42_VAR_"`) yields DSL full name and
      abbreviation `r42` while still exposing the standard planning functions.
- [x] T002 Add `TestNewBaseConfigWithBrandPreservesExplicitDSLNames`, pinning that caller-supplied
      `DslFullName` / `DslAbbreviation` always win over brand derivation.
- [x] T003 Add `TestBrandAbbreviationDerivesFromEnvPrefix`, covering `SOFA_VAR_`, `R42_VAR_`,
      `MINI_VAR_`, and fallback to `AppName` for non-canonical prefixes.
- [x] T004 Add `TestLoadDirectoryContextWithBrandUsesAppNameSuffix`, proving `.r42.hcl` files are
      selected while `.sofa.hcl` files are ignored, with zero syntax diagnostics.
- [x] T005 Add `TestLoadDirectoryContextDefaultKeepsSofaSuffix`, proving the default loader still
      rejects an `r42`-only directory with `no .sofa.hcl files found`.

## Phase 2 — Green: `nib/config`

- [x] T006 Move `internal/config/{base,functions,loader}.go` into `nib/config/` unchanged except
      package-local documentation.
- [x] T007 Add `brand.Config` support through `NewBaseConfigWithBrand` and
      `LoadDirectoryContextWithBrand`; derive the config suffix from `AppName`, DSL names from
      `AppName` / `EnvVarPrefix`, and preserve explicit DSL names.
- [x] T008 Keep `NewBaseConfig` / `LoadDirectoryContext` delegating to `brand.DefaultSofa()` so
      sofa behavior, `.sofa.hcl` discovery, `sofa.sofavars` naming, `SOFA_VAR_` lookup and error
      text are unchanged.
- [x] T009 Verify `go test ./nib/config/... -count=1` passes.

## Phase 3 — Green: `nib/module`

- [x] T010 Move `internal/module/init.go` and `init_test.go` into `nib/module/`, rewriting only the
      `internal/config` import to `nib/config` and the external test import to `nib/module`.
- [x] T011 Verify `go test ./nib/module/... -count=1` passes (local copies, nested modules, remote
      go-getter fetch, credential redaction, upgrade atomicity).
- [x] T012 Leave `internal/module/spec` untouched because it imports `internal/worker/spec` and is
      explicitly out of scope for this slice.

## Phase 4 — Green: `nib/variableschema` and `nib/provider`

- [x] T013 Move `internal/variableschema/schema.go` and `schema_test.go` into
      `nib/variableschema/`, rewriting `internal/config` -> `nib/config` and `internal/spec` ->
      `nib/spec`.
- [x] T014 Move `internal/provider/{config,json_codec,retry,schema}.go` and their tests into
      `nib/provider/`, rewriting `internal/spec` -> `nib/spec`.
- [x] T015 Verify `go test ./nib/variableschema/... ./nib/provider/... -count=1` passes.
- [x] T016 Confirm `nib/provider` and `nib/variableschema` contain no `sofa/internal` import.

## Phase 5 — Green: `nib/mcp` and `nib/mcp/spec`

- [x] T017 Move `internal/mcp/config.go` and `config_test.go` into `nib/mcp/`.
- [x] T018 Move `internal/mcp/spec/schema.go` and `schema_test.go` into `nib/mcp/spec/`, rewriting
      `internal/mcp` -> `nib/mcp`.
- [x] T019 Verify `go test ./nib/mcp/... -count=1` passes (config validation, deterministic block
      IDs, HTTP/stdio selection).
- [x] T020 Confirm the `ServerBlock` HCL tags, `AddressLength`, `ToolID`, `ResourceID` and error
      text are unchanged.

## Phase 6 — Green: `nib/tool/gotool` and `nib/tool/spec`

- [x] T021 Move `internal/tool/gotool/analyze.go` and `analyze_test.go` into `nib/tool/gotool/`,
      rewriting the external test import to `nib/tool/gotool`.
- [x] T022 Move `internal/tool/spec/{constraint,identity,schema}.go` and all three test files into
      `nib/tool/spec/`, rewriting `internal/spec` -> `nib/spec`, `internal/tool/gotool` ->
      `nib/tool/gotool`, `internal/tool/spec` -> `nib/tool/spec`, and `internal/config` ->
      `nib/config` in tests.
- [x] T023 Verify `go test ./nib/tool/gotool/... ./nib/tool/spec/... -count=1` passes (AST
      analysis, constraints, deterministic IDs, `go_tool` / `external_tool` decoding).
- [x] T024 Confirm no HCL block/attribute tag or postcondition type changed; `nib/tool/spec` uses
      `nib/spec.Condition` through the real alias chain.

## Phase 7 — Alias facades in `internal/`

- [x] T025 Replace `internal/config` with `config_alias.go`: aliases for `SourceFile`, `Loaded`;
      forwards for `NewBaseConfig`, `NewBaseConfigWithBrand`, `Functions`,
      `LoadDirectoryContext`, `LoadDirectoryContextWithBrand`.
- [x] T026 Replace `internal/module` with `module_alias.go`: aliases for `FetchFunc`,
      `InitOptions`; forwards for `Init`, `Directory`, `CopyCleanDirectory`, `SingleLabel`,
      `IsLocalSource`, `Fetch`, `RedactSource`, `RedactSourceInError`.
- [x] T027 Replace `internal/variableschema` with `variableschema_alias.go`: `Version`, `Document`,
      `Variable`, `Inspect`, `Marshal`, `FormatText`.
- [x] T028 Replace `internal/provider` with `provider_alias.go`: all exported types, 7 constants,
      `DefaultRetryPolicy`, `MergeRetry`, `ValidateHeaders`, `NormalizeHeaders`,
      `HeadersSensitive`.
- [x] T029 Replace `internal/mcp` with `mcp_alias.go`: 3 timeout constants, `Transport` constants,
      `Config`, `HTTPConfig`, `StdioConfig`.
- [x] T030 Replace `internal/mcp/spec` with `spec_alias.go`: `HTTPBlock`, `StdioBlock`,
      `ServerBlock`.
- [x] T031 Replace `internal/tool/gotool` with `gotool_alias.go`: `Analysis`, `Analyze`,
      `AnalyzeWithDependencies`, `ValidateDependency`.
- [x] T032 Replace `internal/tool/spec` with `spec_alias.go`: `Constraint`, `GoToolConfig`,
      `ExternalToolConfig`, `GoToolBlock`, `ExternalToolBlock`, `NewConstraint`,
      `NewConstraintWithDefaults`, `JSONSchema`.
- [x] T033 Confirm every alias uses `type X = nibpkg.X` and never `type X nibpkg.X`.

## Phase 8 — Verify

- [x] T034 `gofmt -w` the moved packages and facades; no formatting drift.
- [x] T035 `go build ./...` succeeds with no call-site edits outside the moved packages.
- [x] T036 `go vet ./...` succeeds.
- [x] T037 `go run ./cmd/nibboundary ./nib/...` exits 0 with no `[NIB001]` finding.
- [x] T038 `go test ./nib/config/... ./nib/module/... ./nib/variableschema/... ./nib/provider/...
      ./nib/mcp/... ./nib/tool/gotool/... ./nib/tool/spec/... -count=1` passes.
- [x] T039 `go test ./internal/config/... ./internal/module/... ./internal/variableschema/...
      ./internal/provider/... ./internal/mcp/... ./internal/tool/gotool/...
      ./internal/tool/spec/... -count=1` passes (facades compile and `internal/module/spec`
      remains green).
- [x] T040 `go run ./scripts/check-go-quality.go` passes end to end (`gofmt`, `go vet ./...`,
      `nibboundary ./nib/...`, `go test ./... -count=1 -p 1`).
- [x] T041 Confirm the forbidden areas are untouched: no diff under `web/**`,
      `internal/daprhost/**`, `internal/actor/**`, `internal/actorrt/**`, `internal/actorspec/**`,
      `internal/specgen/**`, `internal/artifact/**` or `internal/checkpoint/**`.
- [x] T042 Confirm `internal/module/spec` and `internal/planner` were not moved or modified.

## Phase 9 — Documentation

- [x] T043 Write the slice summary with verification evidence to `/.sofa/artifacts/summary.md`.
