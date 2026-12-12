# Implementation Plan — Slice 181

## Technical Context

- **Language**: Go 1.27.3, module `github.com/lonegunmanb/sofa`.
- **Primary packages moved**: `internal/harness/runtime` → `nib/harness/runtime`,
  `internal/tool/runtime` → `nib/tool/runtime`.
- **Prerequisite packages moved by the same change** (blueprints `178`–`180`, absent from this base):
  `config`, `mcp`, `mcp/spec`, `module`, `module/spec`, `variableschema`, `provider`, `harness`,
  `harness/spec`, `harness/installer`, `plan`, `sandbox/spec`, `sandbox/runtime`, `tool/gotool`,
  `tool/spec`.
- **Dependency shape after move**: `nib/tool/runtime → nib/config, nib/harness/runtime, nib/plan,
  nib/redact, nib/sandbox/runtime, nib/spec, nib/tool/gotool, nib/tool/spec`;
  `nib/harness/runtime → pkg/harnessplugin, nib/mcp, nib/provider, nib/sandbox/runtime`;
  `nib/sandbox/runtime → nib/sandbox/spec, nib/spec, pkg/*` (no `sofa/internal`).
- **Testing**: Tier-1 `go test ./... -count=1 -p 1`; the `//go:build integration` suites keep
  compiling against the facades.
- **Constraints**: no `nib/` → `sofa/internal|cmd|tools` imports; no `web/**`; no
  `internal/actor/**`; no behavior changes; true aliases only.

## Constitution Check

- Spec-First artifacts exist before code (this directory).
- Tests travel with the implementation: in-package (`package X`) test files move into `nib/`, so the
  moved logic keeps its original coverage.
- External (`package X_test`) suites stay in `internal/` where they may legitimately import
  `internal/git`, `internal/worker/spec` and other `internal/` helpers; they exercise the facades and
  therefore prove the alias identity is exact.
- Structural-only diff. The only non-mechanical edits are the two decoupling seams required by
  blueprint `180` (git adapter interface + gatekeeper DTO) and the test-seam accessors they imply.

## Blast Radius

| Package | Importers | Risk | Mitigation |
| --- | --- | --- | --- |
| `internal/harness/runtime` | `internal/worker/runner`, `internal/worker/daemon`, `internal/session`, tests | High | facade + 6 external test suites kept in `internal/` |
| `internal/tool/runtime` | `internal/action/runtime`, `internal/worker/runner`, `internal/session`, tests | High | facade + 5 external test suites kept in `internal/` |
| `internal/sandbox/runtime` | `internal/cli`, `internal/worker/{runner,daemon}`, `nib/harness/runtime`, `nib/tool/runtime` | High | facade + `GitAdapter` seam + default-factory glue |
| `internal/plan`, `internal/config`, `internal/module`, `internal/provider`, `internal/mcp` | planner, CLI, actors, session | High | real aliases; in-package tests moved |
| `internal/tool/spec`, `internal/tool/gotool`, `internal/sandbox/spec`, `internal/harness*` | tools, worker, server | Medium | real aliases; external tests kept |
| `internal/git`, `internal/worker/spec` | repo-wide | Low | `ChangedPath` / `GatekeeperConfig` become aliases to `nib/spec` |

## Design Decisions

### D1 — Facades use genuine aliases and value forwards

A code generator (`go/packages` + `go/types`) emits `internal/<pkg>/alias_nib.go` from the moved
package's exported scope: types become `type X = nibpkg.X` (generic aliases included), constants
`const X = nibpkg.X`, variables `var X = nibpkg.X`, and functions `var F = nibpkg.F`. Type identity,
method sets, composite literals, type switches and reflection-driven tags therefore stay identical,
which is essential for the HCL/JSON encoding in `nib/plan`, `nib/config` and `nib/provider`.

### D2 — Test placement follows package clause

In-package test files (`package runtime`, `package config`, …) cannot test a facade, so they move to
`nib/` with the implementation; their `testdata/` trees are copied so relative fixtures still
resolve. External test files (`package runtime_test`, …) stay in `internal/`, because they
legitimately import `internal/git`, `internal/worker/spec` and `internal/harness/runtime` and would
violate `[NIB001]` if moved. Both layers together prove the facade is a true alias.

### D3 — `nib/sandbox/runtime` owns a narrow git port

`nib/sandbox/runtime` only ever needed `StatusPaths` and `RevertPaths`. It now declares

```go
type GitAdapter interface {
    StatusPaths(ctx context.Context, workspaceDir string) ([]spec.ChangedPath, error)
    RevertPaths(ctx context.Context, workspaceDir string, paths []string) error
}
```

plus `SetDefaultGitAdapterFactory(func() GitAdapter)`. `internal/sandbox/runtime` keeps a 15-line
glue file whose `init()` registers `git.NewCLIAdapter(git.CLIAdapterOptions{})`, so every existing
construction site that passes no adapter (`server_cmd`, `worker_cmd`, `worker_runner`,
`merge_primitive`, `DispatchEngine`) keeps the historical default and `internal/git.Adapter` still
satisfies the port (identical method signatures, identical DTO after aliasing).

### D4 — Shared DTOs live in `nib/spec`

`git.ChangedPath` and `worker/spec.GatekeeperConfig` are pure data. They move to
`nib/spec/changed_path.go` and `nib/spec/gatekeeper.go` (with `Clone`), and the original packages
declare `type X = nibspec.X`. This removes the two forbidden edges without duplicating any type and
without touching `internal/git` or `internal/worker/spec` behavior.

### D5 — Test seams are exported from nib

Three values in `nib/sandbox/runtime` are derived from unexported constants and were previously
exposed through `export_test.go` to the external tests that stay behind in `internal/`. Because
in-package test files are invisible to other packages, they become small documented accessors
(`NodeReapScript`, `NodeContainerBlockingScriptBody`, `IsolatedNestingBackingImagePath`) and
`internal/sandbox/runtime/export_seams_test.go` forwards the old `…ForTest` names, so no existing
test file changes.

### D6 — No source-text edits for the move

The copy step rewrites import paths only (`internal/X` → `nib/X`, `internal/spec` → `nib/spec`,
`internal/redact` → `nib/redact`, `internal/third_party/wontonsched` → `nib/sched`,
`internal/artifact` → `nib/artifact`) and renames the `wontonsched.` qualifier to `sched.`. All
security-relevant bodies move byte-for-byte.

## Implementation Steps

1. Add Spec-First artifacts (this directory).
2. Add `ChangedPath` and `GatekeeperConfig` to `nib/spec`; alias them from `internal/git` and
   `internal/worker/spec`.
3. Copy the 15 prerequisite packages plus the two target packages into `nib/`, rewriting imports.
4. Decouple `nib/sandbox/runtime` from `internal/git`/`internal/worker/spec` (D3, D4).
5. Add the exported test seams (D5) and the internal forwarder.
6. Delete the moved `internal/` implementation files and generate the alias facades (D1).
7. Add `internal/sandbox/runtime/git_default.go` default-factory glue.
8. `gofmt`, `go build ./...`, `go vet ./...`, targeted `go test`, `nibboundary`, then
   `go run ./scripts/check-go-quality.go`.
9. Write `/.sofa/artifacts/summary.md`.
