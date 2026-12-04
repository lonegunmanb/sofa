# Contract: `.sofaplan` Archive Entry Selection

Package: `github.com/lonegunmanb/sofa/internal/plan`

## Entry names

An archive produced by `SaveArchive` contains, besides the generated
`manifest.json` / `plan.json` / optional `plugins.lock.json`:

| Pattern | Included when |
|---|---|
| `bundle/config/**` | Always (from `ArchiveSource.ConfigDir`). |
| `bundle/modules/<rel>/**` | `<rel>` ∈ `collectDeclaredModuleRelDirs(plan, ConfigDir, ModulesDir)` — i.e. runtime-active modules **or** statically declared modules whose `module.Directory(ModulesDir, staticAddr)` exists. |

## Mandatory exclusions

For **regular files only** at any depth:

| Name predicate | Excluded |
|---|---|
| exact `.git` | yes |
| suffix `.sofaplan` | yes |
| suffix `.sofavars` (case-insensitive, trimmed) | yes |
| suffix `.sofavars.json` (case-insensitive, trimmed) | yes |
| exact `.initialized.json` | yes, root `bundle/config` only (`skipInitializedMarker=true`) |

Directories are **not** filtered by the sofaVars predicate. `.git` and `.sofa` directories
are pruned as before. Symlinks remain hard errors.

## Orphan rule

A directory under `ModulesDir` that is neither runtime-active nor statically declared is
excluded (its directory entry is skipped via `fs.SkipDir`). The pre-existing
`TestSaveArchiveExcludesOrphanedModulesAndOverwritesExistingArchive` contract is binding.

## Static declaration rules

- Only direct regular files with suffix `.sofa.hcl` (case-insensitive) in a scanned
  directory contribute labels.
- Only top-level `module "<label>"` blocks (raw `hclsyntax` `len(Labels) == 1`) count.
- Invalid or unreadable `.sofa.hcl` files are ignored without failing `SaveArchive`.
- Nested modules recurse via canonical static address
  `module.<parent>...module.<child>` ⇒ `module.Directory`.
- Cycles / duplicates are collapsed by the visited set.

## Invariants

1. Raw ZIP entry list and extracted tree agree (no entry exists in one and not the other).
2. No entry name matches `*.sofavars` or `*.sofavars.json` (case-insensitive) — zero leakage.
3. Existing `bundle/config` and `bundle/modules` `BundleSHA256` semantics are unchanged;
   entries stay sorted and digests cover exactly the emitted entries.
4. Generated bundle directory markers (`bundle/modules/`) appear only when module entries
   are actually emitted (unchanged `bundleDirs` logic).