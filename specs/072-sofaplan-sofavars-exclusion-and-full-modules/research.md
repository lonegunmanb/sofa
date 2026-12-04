# Research: 072 `.sofaplan` SofaVars Exclusion & Full Static-Module Packaging

**Slice**: `072-sofaplan-sofavars-exclusion-and-full-modules`
**Blueprint**: `docs/stage6/072-sofaplan-sofavars-exclusion-and-full-modules.md`

## 1. Verified anchors (read before writing code)

| Anchor | Location | Verified fact |
| --- | --- | --- |
| Bundle walker | `internal/plan/archive.go` (`walkCleanBundleDir`) | The regular-file branch skips only `.git`, `*.sofaplan`, and (root config only) `.initialized.json`. There is **no** sofaVars predicate today, so `*.sofavars` / `*.sofavars.json` files are copied into `bundle/config/**` and `bundle/modules/**`. |
| Module selection | `internal/plan/archive.go` (`collectBundleEntries`, `collectActiveModuleRelDirs`) | Module bundling is driven exclusively by `Plan` nodes (`node.Kind == "module"`, `Module.BundlePath`). A statically declared module that evaluated to zero instances has no node and is therefore treated as an orphan (its directory is `fs.SkipDir`-ed). |
| Directory matching | `internal/plan/archive.go` (`matchesActiveModuleDir`, `matchesActiveModuleFile`) | Both consume `map[string]struct{}` of slash-separated `ModulesDir`-relative prefixes, so a richer set can be injected with no traversal rewrite. |
| Module layout | `internal/module/init.go` (`Directory`) | `module.Directory(modulesDir, canonicalAddress)` maps `module.a.module.b` → `<modulesDir>/a/b`; `validPathLabel` accepts the labels used in tests (`active`, `inactive_feature`, `nested`). |
| Import cycle | `internal/plan/skills.go` | `internal/plan` already imports `internal/module`, so reusing `module.Directory` in `archive.go` is cycle-free. |
| HCL deps | `go.mod` | `github.com/hashicorp/hcl/v2` and `.../hclsyntax` are direct requirements (used broadly). No dependency change needed. |
| Existing regression guard | `internal/plan/plan_test.go` (`TestSaveArchiveExcludesOrphanedModulesAndOverwritesExistingArchive`) | Asserts `orphan/stale.txt` never appears, an uninstantiated `active` module tree is **not** bundled (config has only `# root`), and `skill_directories = ["modules"]` fails when no modules are bundled. Must remain green unchanged. |

## 2. Design decisions

- **Regular-file-only sofaVars filter.** `isSofaVarsFile` is applied inside the
  `linfo.Mode().IsRegular()` branch only. Directories are never filtered by name, and
  symlinks continue to hard-fail before the check.
- **Read-only HCL scanning, not `config.LoadDirectoryContext`.** Unit tests build synthetic
  empty/incomplete `*.sofa.hcl` files; `LoadDirectoryContext` performs full golden decoding
  and would reject them. `hclsyntax.ParseConfig` discovers declared `module` labels without
  decoding attributes, so it neither re-implements nor bypasses `golden` DAG/planning
  semantics.
- **Raw `hclsyntax` label arity.** `module "x" {}` yields `len(block.Labels) == 1` in raw
  `hclsyntax.Block` (unlike golden's wrapped `Labels == ["module", "x"]`). The scanner uses
  `len == 1` and `Labels[0]`.
- **BFS + visited set.** Static addresses are built as `module.<label>` at the root and
  `parentAddr + ".module." + label` when nested. Directories already present in the set
  (runtime-active or previously visited) are not re-scanned, preventing cycles.
- **Blank dirs degrade gracefully.** A blank `ConfigDir`/`ModulesDir` returns the runtime
  active set unchanged, preserving all existing call sites (e.g. synthetic plans).
- **Corrupt files are non-fatal.** Unreadable/unparseable `.sofa.hcl` files are skipped so a
  placeholder config cannot break `SaveArchive` (and so existing tests that write `# root`
  keep working).

## 3. RED evidence (recorded before implementation)

Command:

```bash
go test ./internal/plan/... -count=1 \
  -run 'TestSaveArchiveExcludesSofaVarsFilesFromConfigAndModules|TestSaveArchiveBundlesConditionalInactiveDeclaredModulesWhileExcludingOrphans'
```

Output (abridged, verbatim messages):

```text
--- FAIL: TestSaveArchiveBundlesConditionalInactiveDeclaredModulesWhileExcludingOrphans (0.00s)
        Error Trace: /workspace/internal/plan/plan_test.go:1264
        Error:       Received unexpected error:
                     stat .../modules/inactive_feature/main.sofa.hcl: no such file or directory
--- FAIL: TestSaveArchiveExcludesSofaVarsFilesFromConfigAndModules (0.00s)
        Error Trace: /workspace/internal/plan/plan_test.go:1189
        Error:       Should be false
        Messages:    archive entry "bundle/config/UPPER.SofaVars" must not be packaged
        Messages:    archive entry "bundle/config/custom.sofavars" must not be packaged
        Messages:    archive entry "bundle/config/prod.auto.sofavars" must not be packaged
        Messages:    archive entry "bundle/config/secrets.auto.sofavars.json" must not be packaged
        Messages:    archive entry "bundle/config/sofa.sofavars" must not be packaged
        Messages:    archive entry "bundle/config/sofa.sofavars.json" must not be packaged
        Messages:    archive entry "bundle/config/sub/leak.auto.sofavars" must not be packaged
        Error Trace: /workspace/internal/plan/plan_test.go:1200
        Error:       Received unexpected error:
                     stat .../modules/active/main.sofa.hcl: no such file or directory
FAIL
FAIL	github.com/lonegunmanb/sofa/internal/plan	0.010s
```

Interpretation:

1. SofaVars files are copied into the ZIP today (`bundle/config/...` messages) — US-1 fails.
2. A declared-but-zero-instance module tree is excluded as an orphan
   (`modules/active` and `modules/inactive_feature` missing) — US-2 fails.

## 4. GREEN verification (after implementation)

Recorded in `tasks.md`; see `quickstart.md` for commands.

## 5. QC-001 — traversal set vs bundle-prefix set

`collectDeclaredModuleRelDirs` originally guarded its BFS with
`if _, exists := active[rel]; exists { continue }`, reusing the bundle-prefix set as the
traversal-visited set. That conflated two concerns: an existing declared directory whose `rel`
was already runtime-active was never enqueued for recursive scanning of its own
`*.sofa.hcl` child declarations.

Observed behaviour on the pre-fix code: a nested zero-instance child under an *active* parent
was **still packaged**, because `walkCleanBundleDir` matches any path beneath an active prefix
and therefore walks that module's entire subtree — the probe emitted
`bundle/modules/parent/nested/main.sofa.hcl`. So the claimed *omission* was not reproducible,
but the guard was a genuine latent defect: correctness depended on incidental subtree-walk
behaviour rather than on the declared-module recursion itself.

Fix: a dedicated `scanned map[string]struct{}` keyed by static module address gates queueing
(exactly one traversal per declared directory, cycles impossible because addresses grow
monotonically), while `active` remains purely the `bundle/modules` prefix set.
Regression: `TestSaveArchiveBundlesNestedDeclaredModulesUnderActiveParent`.