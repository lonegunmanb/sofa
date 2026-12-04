# Data Model: 072 `.sofaplan` SofaVars Exclusion & Full Static-Module Packaging

## Entities

### `ArchiveSource` (existing, `internal/plan/archive.go`)

| Field | Type | Role in this slice |
|---|---|---|
| `ConfigDir` | `string` | Root config directory walked into `bundle/config/**`; also the seed for static module-label scanning. Blank ⇒ declared-module expansion is skipped. |
| `ModulesDir` | `string` | Module cache (`.sofa/modules`); candidates resolved via `module.Directory`; walked into `bundle/modules/**`. Blank ⇒ declared-module expansion is skipped. |
| `RootSourceDir` | `string` | Unchanged; used by skill normalization. |
| `PluginLock` | `*harness.PluginLockFile` | Unchanged. |

### `Plan` / `ModuleSpec.BundlePath` (existing, read-only here)

- `Plan.nodes[*].Kind == "module"` with `Module *ModuleSpec` exposes `BundlePath`
  (e.g. `modules/active`). `collectActiveModuleRelDirs` keeps deriving runtime-active
  relative dirs from these — unchanged baseline.
- `Plan.directory` is not used for module discovery in this slice.

### `collectDeclaredModuleRelDirs(planned *Plan, configDir, modulesDir string) map[string]struct{}`

Return shape: a set of **slash-separated paths relative to `ModulesDir`**, e.g.
`{"active", "inactive_feature", "inactive_feature/nested"}`. The same set is consumed by
`matchesActiveModuleDir` / `matchesActiveModuleFile` through `walkCleanBundleDir`'s
`activePrefixes` parameter.

Construction:

1. Seed with `collectActiveModuleRelDirs(planned)` (runtime-active modules).
2. If `strings.TrimSpace(configDir) == ""` or `strings.TrimSpace(modulesDir) == ""`, return
   the seed unchanged.
3. BFS queue starts with `{scanDir: configDir, staticAddr: ""}`.
4. For each queued directory, `scanDeclaredModuleLabels(scanDir)` yields declared top-level
   labels.
5. For each label: `addr := "module." + label` at root, else `parentStaticAddr + ".module." + label`.
6. `candDir, err := module.Directory(modulesDir, addr)`; on error or non-directory, skip.
7. `rel := filepath.ToSlash(relPath(modulesDir, candDir))`; add to the set if new.
8. If newly added, enqueue `{scanDir: candDir, staticAddr: addr}` (dedupe prevents cycles).

### `scanDeclaredModuleLabels(dir string) []string`

- Reads direct children that are regular files whose lower-cased name ends with `.sofa.hcl`.
- Parses each with `hclsyntax.ParseConfig(src, filename, hcl.Pos{Line: 1, Column: 1})`.
- Collects `block.Type == "module" && len(block.Labels) == 1` ⇒ `block.Labels[0]`.
- Unreadable / unparseable files are skipped silently.
- Labels are deduplicated and returned deterministically (sorted).

### `isSofaVarsFile(fileName string) bool`

```
lower := strings.ToLower(strings.TrimSpace(fileName))
return strings.HasSuffix(lower, ".sofavars") || strings.HasSuffix(lower, ".sofavars.json")
```

Applied only to **regular files** inside `walkCleanBundleDir`; directories are never matched.

## Archive entry contract (summary)

| Entry prefix | Content |
|---|---|
| `bundle/config/**` | All static files except `.git`, `*.sofaplan`, `.initialized.json` (root-only), and `*.sofavars*`. |
| `bundle/modules/<rel>/**` | Only directories in the declared-module set; same file exclusions. |
| `manifest.json`, `plan.json`, `plugins.lock.json` | Unchanged generated entries. |