# Summary: Shared `nib/session` Shell Probe Enhancements

Consolidates GitHub Issues #92 (B.2/B.4), #93 (B.4), and #94 (B.3) in `nib/session/workspace_probe.go` with full test coverage in `nib/session/read_budget_test.go`.

## Changes

- **Windows null sinks & normalization**: `isNullOrFDRedirectTarget` and `hasNonNullTeeTarget` now recognize `$null` and `nul` case-insensitively alongside `/dev/null` and fd redirects; `commandBaseName` splits on `/` and `\` and strips a trailing `.exe` case-insensitively.
- **Shell unwrapping & prefix stripping**: `extractShellDashCScript` skips `--login`, `--noprofile`, `--norc`, and `-o <opt>`, and recognizes PowerShell `-Command`/`-c` and `cmd /c` case-insensitively. Both `unwrapShellDashC` and `isExplicitWriteCommandWords` unwrap `bash`, `sh`, `powershell`, `pwsh`, and `cmd`. `stripLeadingEnvWords` iteratively strips `KEY=VAL`, `env`/`/usr/bin/env`, and `timeout <dur>`.
- **PowerShell cmdlets**: added read cmdlets/aliases (`get-content`, `gc`, `type`, `get-childitem`, `gci`, `select-string`, `sls`, `get-item`, `gi`, `test-path`, `get-location`, `gl`) to `pureReadCommands`, and write cmdlets/aliases (`set-content`, `sc`, `add-content`, `ac`, `out-file`, `new-item`, `ni`, `copy-item`, `move-item`, `remove-item`, `ri`, `del`, `clear-content`, `rename-item`) to `explicitWriteCommands`.
- **Verifier parsing**: `uv run` skips `--directory`/`--project`/`--frozen`/`--no-sync` and recognizes `pytest` or `python`/`python3 -m pytest`; Python skips `-B`/`-u`/`-I`; Go skips leading `-C <dir>` and `go run` key/value flags `-tags`/`-exec`/`-C`; npm/pnpm recognize `run test|lint|typecheck|check`; npx supports `vue-tsc --noEmit`; cargo adds `clippy`.
- **AWK classification**: `isPureReadAwk` skips words carrying `hasUnquotedGT`; `hasAwkFileOutput` uses a small `awkOutputState` scanner that rejects `>>` and `print`/`printf` file-output redirection while allowing comparisons such as `if ($1 > 10)` inside quoted programs. Helpers keep cognitive complexity within the `gocognit <= 30` gate.
- **Tests**: added table-driven tests for all required classification and `isExplicitShellWrite` cases, plus `TestCappedReadOnlyBucket_NullSinkReadsAndWrappedWrites` for zero-token bucket integration.
- **Spec artifacts**: `specs/fix-issues92-94-nib-shell-probe/spec.md`, `plan.md`, and `tasks.md` (all tasks checked).

## Verification

- `go test ./nib/session -count=1` — pass
- `go test -race ./nib/session -count=1` — pass
- `go vet ./nib/session` — pass
- `go run ./cmd/nibboundary ./nib/...` — pass
- `go run ./scripts/check-go-quality.go` — pass (golangci-lint 0 issues; all affected package tests pass)
