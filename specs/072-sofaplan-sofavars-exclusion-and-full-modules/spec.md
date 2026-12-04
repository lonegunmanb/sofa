# Feature Specification: `.sofaplan` SofaVars Exclusion and Full Static-Module Packaging

**Feature Directory**: `specs/072-sofaplan-sofavars-exclusion-and-full-modules/`

**Created**: 2026-12-04

**Status**: Implemented by this slice

**Blueprint**: `docs/stage6/072-sofaplan-sofavars-exclusion-and-full-modules.md` (verbatim authority)

**Depends on**: Stage 5 (`055`) `.sofaplan` archive foundations; independent of `056`–`071`.

## Goal

The `.sofaplan` archive is the transferable unit of a planned run: it is uploaded to the
control plane and may later be re-compiled server-side (e.g. by `fork`). Two defects must be
closed:

1. **No local variable leakage.** `SaveArchive` currently copies every regular file under
   `bundle/config/**` and the included module trees, including the developer's local
   `*.sofavars` / `*.sofavars.json` variable-assignment files. Those files hold plaintext
   secrets and would silently override the server-managed tiered variable precedence after a
   server-side re-compile.
2. **All statically declared modules are packaged.** `SaveArchive` only bundles module
   directories that produced a runtime instance in the `Plan`. A legally declared module that
   evaluated to zero instances (e.g. `for_each = toset([])`) is dropped, so a later `fork`
   that flips the condition on cannot populate its inputs — even though the module is already
   initialized in `.sofa/modules`.

## User Stories

### US-1 — Local variable files never leave the developer machine

As a developer running `sofa plan`, I want the produced `.sofaplan` to contain **zero**
`*.sofavars` / `*.sofavars.json` files, so that neither my secrets nor my local overrides are
uploaded and so that a server-side `fork` re-compile uses only the server-managed variable
tiers.

**Acceptance**
- `SaveArchive` skips every regular file whose name ends with `.sofavars` or
  `.sofavars.json` (case-insensitive, surrounding whitespace tolerant), at any depth of
  `bundle/config/` and `bundle/modules/`.
- This covers `sofa.sofavars`, `sofa.sofavars.json`, `prod.auto.sofavars`,
  `secrets.auto.sofavars.json`, `custom.sofavars`, and arbitrarily nested files such as
  `sub/leak.auto.sofavars` and `modules/<mod>/leak.auto.sofavars`.
- All other static files (`*.sofa.hcl`, `skills/**`, scripts, etc.) are packaged unchanged.
- Directories are never filtered by this rule (a directory whose name merely ends in
  `.sofavars` is not a regular file and is unaffected).

### US-2 — Zero-instance declared modules survive a later `fork`

As a run operator, I want every statically declared and already-initialized module bundled,
so that a `fork` that turns a `for_each` condition on can execute without re-fetching modules.

**Acceptance**
- Every top-level `module "<label>"` block in `source.ConfigDir/*.sofa.hcl` whose
  `module.Directory(source.ModulesDir, "module.<label>")` exists is packaged under
  `bundle/modules/<rel>/**`, even when the `Plan` contains no `module.<label>` node.
- Recursion continues into each included module's own `*.sofa.hcl` child `module` blocks,
  using `module.Directory(modulesDir, parentStaticAddr + ".module." + label)`; cycles are
  deduplicated.
- Module directories that are **not** statically declared remain excluded as orphans.
- Modules present as runtime `Plan` nodes are still bundled (existing `collectActiveModuleRelDirs`
  behaviour is preserved).

## Frozen Invariants

1. **Zero leakage.** No archive entry name may end (case-insensitive) in `.sofavars` or
   `.sofavars.json`. This holds for the raw ZIP entry list as well as the extracted tree.
2. **Orphan exclusion preserved.** `TestSaveArchiveExcludesOrphanedModulesAndOverwritesExistingArchive`
   must pass **unchanged**: an undeclared `modulesDir/orphan` is never bundled, and
   `skill_directories = ["modules"]` still fails when no module is bundled.
3. **No `golden` re-implementation.** Static label scanning is read-only HCL syntax parsing
   (`hclsyntax.ParseConfig`) used only to discover declared module labels for bundling; it
   does not decode, validate, evaluate, or replace `golden` plan/apply semantics.
4. **Corrupt/absent config is non-fatal for packaging.** An unreadable or syntactically
   invalid `*.sofa.hcl` during static scanning is skipped silently; it never blocks
   `SaveArchive` of an otherwise valid `Plan`.
5. **Determinism unchanged.** Bundle entries stay sorted; the manifest `BundleSHA256` still
   covers exactly the emitted entries.
6. **Scope lock.** Only `internal/plan/archive.go`, `internal/plan/plan_test.go`, and this
   spec directory change. `internal/planner`, `internal/actor`, `internal/server`, and
   `internal/cli` are untouched.

## Acceptance Scenarios

### AS-1 — Config and module sofaVars are dropped
Given `configDir` with `main.sofa.hcl`, `sofa.sofavars`, `sofa.sofavars.json`,
`prod.auto.sofavars`, `secrets.auto.sofavars.json`, `custom.sofavars`,
`sub/leak.auto.sofavars`, and an included module tree containing
`active/leak.auto.sofavars`;
When `SaveArchive` then `LoadArchive`;
Then `main.sofa.hcl` (and the module's `main.sofa.hcl`) exist, and **no** `*.sofavars*`
entry exists in the extracted tree or the raw ZIP entry list.

### AS-2 — Conditional inactive module bundled, orphan excluded
Given `configDir/main.sofa.hcl` declaring `module "inactive_feature"` with
`for_each = toset([])`, an initialized `modulesDir/inactive_feature/main.sofa.hcl`
(plus a nested child module), and an undeclared `modulesDir/orphan/stale.txt`;
When a `Plan` without any `module.inactive_feature` instance runs `SaveArchive` + `LoadArchive`;
Then `loaded.ModulesDir` contains `inactive_feature/main.sofa.hcl` (and the nested child), and
does **not** contain `orphan/stale.txt`.

### AS-3 — Existing behaviour unregressed
Given the pre-existing archive test suite;
When `go test ./internal/plan/... -count=1` runs;
Then all tests, especially `TestSaveArchiveExcludesOrphanedModulesAndOverwritesExistingArchive`,
pass unchanged.

## Non-Goals

- No change to how variables are collected, merged, or prioritized at runtime.
- No change to the `.sofaplan` manifest format, plan JSON, or plugin lock.
- No deletion of `*.sofavars` files from the developer's working tree.
- No packaging of module directories that are neither declared nor referenced by the plan.