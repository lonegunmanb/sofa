# Implementation Plan: Shared `nib/session` Shell Probe Enhancements

**Feature**: `fix-issues92-94-nib-shell-probe`  
**Scope**: `nib/session/workspace_probe.go`, `nib/session/read_budget_test.go`, and this specification directory only.

## Technical Approach

1. **Baseline characterization** - Add table-driven tests to `read_budget_test.go` first, pinning every classification and explicit-write contract from Issues #92/#93/#94 and confirming the expected failures.
2. **Normalization primitives** - Update `commandBaseName`, `isNullOrFDRedirectTarget`, and `hasNonNullTeeTarget` with small pure helpers to keep each function under the `funlen <= 80` and `gocognit <= 30` gates.
3. **Prefix and wrapper unwrapping** - Refactor `stripLeadingEnvWords` into an iterative prefix stripper; add `isUnwrappableShell` and extend `extractShellDashCScript` to skip shell options and recognize PowerShell/cmd command switches; wire both `unwrapShellDashC` and `isExplicitWriteCommandWords` through the shared shell list.
4. **Command tables** - Extend `pureReadCommands` and `explicitWriteCommands` with the required PowerShell cmdlets and aliases, lowercased to match existing command normalization.
5. **Verifier parsing** - Add small helpers for `uv run` option skipping, Python short flags, and node package scripts; extend `go` verifier parsing for leading `-C` and Go run key/value flags; add `vue-tsc --noEmit` and `cargo clippy`.
6. **AWK classifier** - Skip words carrying `hasUnquotedGT`; retain `system(` rejection; replace the blanket `>` check with a small scanner that tracks awk string literals, parentheses, comments, and `print`/`printf` statement context to reject `>>` and output redirection without rejecting comparisons.
7. **Verification** - Run targeted `nib/session` tests, `go vet`, `nibboundary`, and `go run ./scripts/check-go-quality.go`; inspect lint output for `funlen`, `gocognit`, and other enabled linters.

## Constitution Check

- **No Spec, No Code**: `spec.md`, `plan.md`, and `tasks.md` exist before production edits; failing tests precede implementation.
- **TDD**: Test tasks T001-T004 are written and run red before implementation tasks T006-T008.
- **NIB001/NIB002**: `nib/session` imports only standard library packages already in use; no `sofa/internal`, `sofa/cmd`, `sofa/tools`, HCL, or DAG imports.
- **Zero-Git Guard**: No `os/exec`, no literal `"git"` invocation, no Git process spawning in production files.
- **Quality Gates**: Functions are decomposed into short helpers to satisfy `funlen <= 80` and `gocognit <= 30`; no `nolint` suppressions planned.
- **Parallel Sibling Isolation**: Only `nib/session/workspace_probe.go`, `nib/session/read_budget_test.go`, and `specs/fix-issues92-94-nib-shell-probe/**` (plus the required artifact summary) are modified.

## Key Design Decisions

- Keep `extractShellDashCScript(args []string) (string, bool)` signature stable and make it option-aware so existing internal callers and any same-package tests continue to compile.
- Treat `$null` and `nul` case-insensitively, but keep `/dev/null` exact to avoid weakening POSIX path semantics.
- Preserve conservative `ClassifyShellCommand` behavior for `tee` (still `Unknown`), while `isExplicitShellWrite` uses `hasNonNullTeeTarget` to avoid treating `tee $null`/`tee nul` as an explicit workspace write.
- Model awk output redirection contextually instead of using substring checks on `>` so `if ($1 > 10)` and parenthesized comparisons remain pure reads.

## Complexity Tracking

No constitution exceptions are required. All changed production functions remain within lint limits without suppressions.
