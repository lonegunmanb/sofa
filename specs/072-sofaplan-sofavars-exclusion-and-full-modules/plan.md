# Implementation Plan: 072 `.sofaplan` SofaVars Exclusion & Full Static-Module Packaging

## Technical Context

- Go `internal/plan` only. No new module dependency: `github.com/hashicorp/hcl/v2` and
  `github.com/hashicorp/hcl/v2/hclsyntax` are already direct requirements.
- `internal/plan` already imports `internal/module` (see `internal/plan/skills.go`), so
  reusing `module.Directory` introduces no import cycle.
- Tier 1 tests only (pure filesystem + ZIP + HCL syntax parsing); no container, Git, or Dapr.

## Constitution Check (I–VI)

| Principle | Compliance |
|---|---|
| I. Spec-First | This directory precedes production code. |
| II. TDD | RED tests in `internal/plan/plan_test.go` precede GREEN changes in `archive.go`; RED evidence recorded in `research.md` §3. |
| III. Pure core & real-dependency boundaries | `archive.go` stays pure filesystem/ZIP; HCL syntax is parsed read-only. No `os/exec`, container CLI, or Dapr coupling. |
| IV. Runtime enforcement | Packaging rules are enforced in code, not prompts; no prompt-level filtering of secrets. |
| V. Single-node/distributed parity | Archive format and single-node/distributed behaviour are unchanged; only entry selection changes. |
| VI. Research-first & surgical sizing | Two files (plus specs); verified `walkCleanBundleDir`, `collectBundleEntries`, `collectActiveModuleRelDirs`, and `module.Directory` before coding. |

## No `golden` Re-implementation

`scanDeclaredModuleLabels` uses `hclsyntax.ParseConfig` only to enumerate top-level
`module` block labels for bundle selection. It never decodes attributes, never evaluates
`for_each` / `depends_on` / `precondition` / `dynamic`, and never replaces `golden` block
registration, DAG construction, or plan/apply traversal.

## Per-File Changes

| File | Change |
|---|---|
| `internal/plan/plan_test.go` | Add `TestSaveArchiveExcludesSofaVarsFilesFromConfigAndModules` and `TestSaveArchiveBundlesConditionalInactiveDeclaredModulesWhileExcludingOrphans` (RED first). |
| `internal/plan/archive.go` | Add `isSofaVarsFile`; skip sofaVars regular files in `walkCleanBundleDir`; add `scanDeclaredModuleLabels` and `collectDeclaredModuleRelDirs`; use the new collector in `collectBundleEntries`; add `hcl` + `hclsyntax` imports. |
| `specs/072-.../spec.md` | Feature spec (this slice). |
| `specs/072-.../plan.md` | This plan. |
| `specs/072-.../data-model.md` | Entity shapes. |
| `specs/072-.../contracts/archive.md` | Archive entry contract. |
| `specs/072-.../research.md` | Verified anchors + RED evidence + decisions. |
| `specs/072-.../quickstart.md` | Verification commands. |
| `specs/072-.../tasks.md` | TDD-ordered tasks, all ticked at completion. |

## Reflection / Complexity Tracking

- The static scanner deliberately duplicates a *tiny* amount of HCL walking rather than
  calling `config.LoadDirectoryContext`, because unit tests build synthetic empty
  `*.sofa.hcl` files and the blueprint requires silent tolerance of unparseable files.
  `config.LoadDirectoryContext` performs full decoding/validation which would make packaging
  fail on placeholder configs and would couple archive selection to `golden` config load.
- Directory filtering in `walkCleanBundleDir` already supports a prefix set
  (`matchesActiveModuleDir`); `collectDeclaredModuleRelDirs` feeds the same set type so no
  traversal rewrite is needed.