# Implementation Plan: Slice 200

## Approach

Structural-first, behavior-preserving relocation. Group the moves into topologically safe batches,
rewrite `import` paths repository-wide, then add transitional aliases/adapters for the four mixed
packages. Verify compilation after each batch so a `[NIB001]` reverse-dependency deadlock is never
introduced.

## Step 1 — Pure package moves

- Move `nib/actor/{run,config,mergeapi}` to `internal/actor/...`.
- Move `nib/{config,module,plan,variableschema,hcloverride}` to `internal/...`.
- Move `nib/spec/{condition,cty,sandbox_runtime}.go` to `internal/spec`.
- Move `nib/{gitx,actor/mcpjournal,mcpserver}` to `internal/git/substrate`,
  `internal/actor/mcpjournal`, `internal/mcpserver`.
- Rewrite import paths and `go build ./...`.

## Step 2 — Legacy execution stack

- Move `nib/actor/node` (plus the pre-existing `internal/actor/node` mirror and `sofahooks`) to
  `internal/legacy/node`.
- Move `nib/worker/{daemon,executor}` to `internal/legacy/worker/...`.
- Move `nib/server` over the alias shell at `internal/server` and re-add the domain-layer wiring.
- Move `nib/examples/minimal_domain` to `internal/examples/minimal_domain`.
- Rewrite imports and `go build ./...`.

## Step 3 — Mixed-package splits with aliases/adapters

- `nib/harness/spec`: keep pure `HarnessConfig`; move HCL `HarnessBlock`/cty `Options` to
  `internal/harness/spec`; add `HarnessConfig.Pure()` / `HarnessConfigFromPure`; update planner,
  runner and harness-lock callers to pass `.Pure()`.
- `nib/sandbox/spec`: keep pure DTOs/validators; move `SandboxBlock` to
  `internal/sandbox/spec/schema_block.go`; add `alias.go` re-exporting pure types/consts/functions;
  add a `nib/spec` `ValidateConstraintAttribute` wrapper and a local scheduling-operator normalizer.
- `nib/tool/gotool`: keep `ValidateDependency`; move AST/cty analysis to `internal/tool/gotool`.
- `nib/provider`: keep `RetryPolicy`; move HCL schema/json codec/config to `internal/provider` and
  alias `retry.go` from the internal side.

## Step 4 — Tests and boundary gates

- Move `nib/sandbox/spec/schema_driver_test.go` to `internal/sandbox/spec`.
- Drop the obsolete `TestExampleImportsNoSofaInternals` firewall (the example now legitimately
  imports `internal/server`).
- Restore `tools/linters/nibboundary/analyzer_test.go` fixtures to `nib/...` package paths.
- Replace the snapshot coupling assertion with `TestNibHasZeroHCLAndLegacyCoupling` and regenerate
  `tests/arch/testdata/nib_dependency_snapshot.json`.

## Step 5 — Verification

- `gofmt -l` clean, `go build ./...`, `go vet ./...`.
- `go list -deps ./nib/...` grep for forbidden trees returns empty.
- `go run ./cmd/nibboundary ./nib/...`, `go run ./cmd/hookspurity ./nib/...`.
- `go run ./scripts/check-go-quality.go` (full gate incl. `golangci-lint` and `go test ./...`).
- Confirm `git diff` for `nib/specgen/**` and `cmd/sofa-spec-gen/**` is empty versus pre-slice.
