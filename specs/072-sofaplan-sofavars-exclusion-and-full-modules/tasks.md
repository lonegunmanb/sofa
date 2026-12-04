# Tasks: 072 `.sofaplan` SofaVars Exclusion & Full Static-Module Packaging

**Input**: `spec.md`, `plan.md`, `research.md`, `data-model.md`, `contracts/archive.md`

**Rule**: RED tests precede GREEN implementation. RED evidence is recorded in
`research.md` §3.

## Story 1 — SofaVars files never enter the archive

- [x] T1.1 (RED) `internal/plan/plan_test.go`: `TestSaveArchiveExcludesSofaVarsFilesFromConfigAndModules`
  creates `main.sofa.hcl`, `sofa.sofavars`, `sofa.sofavars.json`, `prod.auto.sofavars`,
  `secrets.auto.sofavars.json`, `custom.sofavars`, `UPPER.SofaVars`, `sub/leak.auto.sofavars`,
  and an included module's `active/leak.auto.sofavars`; asserts every sofaVars name is absent
  from both the raw ZIP entry list and the extracted tree, while `main.sofa.hcl` and the
  module's `main.sofa.hcl` remain.
- [x] T1.2 (GREEN) `internal/plan/archive.go`: add `isSofaVarsFile` and skip matching
  **regular files** in `walkCleanBundleDir` (directories untouched).

## Story 2 — Package every statically declared module, still excluding orphans

- [x] T2.1 (RED) `internal/plan/plan_test.go`:
  `TestSaveArchiveBundlesConditionalInactiveDeclaredModulesWhileExcludingOrphans` declares
  `module "inactive_feature" { for_each = toset([]) ... }`, initializes that module plus a
  nested `module "nested"`, and drops an orphan `stale.txt`; a `Plan` without the module
  instance must still bundle the module and its nested child, and never the orphan.
- [x] T2.2 (GREEN) `internal/plan/archive.go`: add `scanDeclaredModuleLabels`
  (`hclsyntax.ParseConfig`, `len(Labels) == 1`, silent skip on error) and
  `collectDeclaredModuleRelDirs` (runtime-active seed + BFS over `module.Directory` with a
  visited set).
- [x] T2.3 (GREEN) `internal/plan/archive.go`: `collectBundleEntries` uses
  `collectDeclaredModuleRelDirs(planned, source.ConfigDir, source.ModulesDir)`.
- [x] T2.4 (REFACTOR) Extract `staticModuleAddress(parentStaticAddr, label)`; label scanning
  and static-address building remain pure helpers.
- [x] T2.5 (GREEN) Regression: `TestSaveArchiveExcludesOrphanedModulesAndOverwritesExistingArchive`
  passes unchanged (orphan exclusion, uninstantiated module exclusion, `skill_directories`
  failure preserved).
- [x] T2.6 (QC-001) `internal/plan/archive.go`: separate traversal bookkeeping from bundle
  inclusion. A dedicated `scanned map[string]struct{}` (keyed by static module address) gates
  queueing, so every existing declared module directory is traversed exactly once even when
  its `rel` is already in the runtime-active seed; `active[rel]` stays the `bundle/modules`
  prefix set. Regression test:
  `TestSaveArchiveBundlesNestedDeclaredModulesUnderActiveParent` (runtime-active parent whose
  `*.sofa.hcl` declares a zero-instance nested child, which must be packaged).

## Gate fix (gatekeeper `go_quality`)

- [x] T3.1 (RED→GREEN) `go run ./scripts/check-go-quality.go` failed on the pre-existing
  (HEAD~1 `0ef520d`) `internal/sandbox/runtime` `TestBuildRunArgsMatrixAndGuards`: that fix
  omitted `--init` for **every** detached layout (`if !layout.Detached`) instead of only the
  shared node container, contradicting `docs/harness-plugin-contract.md` ("agent session
  containers use `--init`") and the detached agent-session contract asserted at
  `podman_test.go:188`.
- [x] T3.2 (GREEN) `internal/sandbox/runtime/spec.go`: add explicit
  `SessionMountLayout.SharedNodeContainer`; omit `--init` only when it is set.
  `internal/sandbox/runtime/podman.go`: `NodeContainerLayout` sets `SharedNodeContainer: true`.
  Node containers keep PID 1 = `NodeContainerBlockingScript` (057 contract); detached agent
  session containers keep `--init`.
- [x] T3.3 Verified: `go run ./scripts/check-go-quality.go` exits 0.

> Scope note: this is a gate-blocking, pre-existing regression from the immediately preceding
> commit; it is unrelated to archive packaging and confined to `internal/sandbox/runtime`
> (never touching the forbidden `internal/planner`, `internal/actor`, `internal/server`,
> `internal/cli`).

## Verification gates

- [x] `gofmt -l .` (empty)
- [x] `go vet ./...`
- [x] `go test ./internal/plan/... -count=1` (also `-race`)
- [x] `go test ./internal/sandbox/... -count=1`
- [x] `go run ./scripts/check-go-quality.go` (exit 0, full `go test ./...`)

## Scope lock

- [x] Only `internal/plan/archive.go`, `internal/plan/plan_test.go`,
  `internal/sandbox/runtime/spec.go`, `internal/sandbox/runtime/podman.go` (gate-blocking
  pre-existing regression documented above), and
  `specs/072-sofaplan-sofavars-exclusion-and-full-modules/**` modified.