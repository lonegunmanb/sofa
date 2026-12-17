# Feature Specification: Shared `nib/session` Shell Probe Enhancements

**Feature Branch**: `fix-issues92-94-nib-shell-probe`  
**Issues**: GitHub Issues #92 (B.2 / B.4), #93 (B.4), #94 (B.3)  
**Status**: Completed  
**Input**: Consolidate shared `nib/session/workspace_probe.go` shell-classification fixes for Windows PowerShell null sinks and `.exe` normalization, shell-wrapper and prefix unwrapping, PowerShell read/write cmdlets, verifier option handling, and `awk` redirection classification.

## User Scenarios & Testing

### User Story 1 - Windows PowerShell commands classify accurately (Priority: P1)

A writable worker on Windows runs PowerShell or `cmd` commands through the host shell tool. The read-only budget classifier must treat `2>$null` / `2>nul` as null sinks, normalize Windows executable paths (both separators and `.exe`), unwrap `powershell`/`pwsh`/`cmd` scripts, and recognize PowerShell read/write cmdlets so pure reads are not mistaken for writes and writes cannot bypass the probation lock.

**Why this priority**: Misclassifying `2>$null` causes legitimate verifiers to miss `+15` refills and lets `Get-Content foo.go 2>$null` bypass the zero-token lock as an explicit write.

**Independent Test**: Table-driven `ClassifyShellCommand` and `isExplicitShellWrite` tests cover `2>$null`, `2>NUL`, `tee $null`, `powershell -Command`, `pwsh -c`, `cmd /c`, Windows command base names, and PowerShell read/write cmdlets.

**Acceptance Scenarios**:

1. **Given** `rg foo 2>$null`, **When** classified, **Then** it is `ShellCommandPureRead` and `isExplicitShellWrite` is `false`.
2. **Given** `go test ./... 2>$null`, **When** classified, **Then** it is `ShellCommandVerifier`.
3. **Given** `cat a | tee $null` or `tee NUL`, **When** checked, **Then** `isExplicitShellWrite` is `false`.
4. **Given** `Get-Content foo.go 2>$null` and `powershell -Command "Get-Content foo.go 2>$null"`, **When** classified, **Then** both are `ShellCommandPureRead`.
5. **Given** `powershell -Command "Set-Content a.txt hi"`, **When** checked, **Then** `isExplicitShellWrite` is `true`.
6. **Given** `C:\Tools\pwsh.EXE`, **When** normalized, **Then** the command base name is `pwsh`.

### User Story 2 - Shell wrappers and prefix commands unwrap safely (Priority: P1)

Agents commonly invoke commands through `bash -o pipefail -c`, `bash --noprofile --norc -c`, `env KEY=VAL`, or `timeout <dur>`. The classifier must skip wrapper options, strip environment/timeout prefixes, and recursively classify the underlying command while still detecting explicit writes inside wrapped scripts.

**Why this priority**: Without unwrapping, legitimate verifiers lose refill credit and wrapped shell writes can be misclassified.

**Independent Test**: Classification and explicit-write tests for `bash -o pipefail -c`, `bash -lc`, `--login`/`--noprofile`/`--norc`, `env`/`/usr/bin/env` with `KEY=VAL`, `timeout <dur>`, and wrapped PowerShell/cmd writes.

**Acceptance Scenarios**:

1. **Given** `bash -o pipefail -c "go test ./..."`, **When** classified, **Then** it is `ShellCommandVerifier`.
2. **Given** `env FOO=1 go test ./...` or `timeout 60s go test ./...`, **When** classified, **Then** both are `ShellCommandVerifier`.
3. **Given** `powershell -Command "Set-Content a.txt hi"`, **When** checked for explicit writes, **Then** it returns `true`; `cmd /c "del a.txt"` likewise returns `true`.

### User Story 3 - Verifier and AWK forms classify without false negatives (Priority: P1)

Verification commands with tool-specific flags must trigger verifier classification, and pure-read `awk` commands with comparison operators or null/fd redirections must stay pure reads while file-output `awk` redirections remain `Unknown`.

**Why this priority**: False negatives prevent verifier refill; false positives block legitimate `awk` reads or hide file writes.

**Independent Test**: Table-driven tests for `uv run`, `python`/`python3`, `go -C`, `go run -tags/-exec/-C`, `npm`/`pnpm run`, `npx vue-tsc --noEmit`, `cargo clippy`, and `awk` comparison vs `print`/`printf` redirection.

**Acceptance Scenarios**:

1. **Given** `uv run --directory sub pytest`, **When** classified, **Then** it is `ShellCommandVerifier`.
2. **Given** `go -C dir test ./...`, **When** classified, **Then** it is `ShellCommandVerifier`.
3. **Given** `go run -tags formal ./scripts/check-go-quality.go`, **When** classified, **Then** it is `ShellCommandVerifier`.
4. **Given** `npm run test`, `npm run lint`, `pnpm run typecheck`, `npx vue-tsc --noEmit`, or `cargo clippy`, **When** classified, **Then** each is `ShellCommandVerifier`.
5. **Given** `awk '{if ($1 > 10) print}'`, **When** classified, **Then** it is `ShellCommandPureRead`.
6. **Given** `awk '{print $1 > "out.txt"}'`, **When** classified, **Then** it is `ShellCommandUnknown`.

## Functional Requirements

- **FR-001**: `isNullOrFDRedirectTarget` and `hasNonNullTeeTarget` MUST recognize `$null` and `nul` case-insensitively in addition to `/dev/null` and fd redirections.
- **FR-002**: `commandBaseName` MUST split on `/` and `\` and strip a trailing `.exe` case-insensitively.
- **FR-003**: `extractShellDashCScript` MUST skip `--login`, `--noprofile`, `--norc`, and `-o <opt>`, and recognize `-Command` / `-c` case-insensitively plus `/c` case-insensitively.
- **FR-004**: Both `unwrapShellDashC` and `isExplicitWriteCommandWords` MUST unwrap `bash`, `sh`, `powershell`, `pwsh`, and `cmd`.
- **FR-005**: `stripLeadingEnvWords` MUST strip leading `KEY=VAL`, `env` / `/usr/bin/env`, and `timeout <dur>` prefixes iteratively.
- **FR-006**: `pureReadCommands` MUST include PowerShell read cmdlets and aliases; `explicitWriteCommands` MUST include PowerShell write cmdlets and aliases.
- **FR-007**: `isVerifierInvocation` MUST support the specified `uv`, `python`/`python3`, `go`, `npm`/`pnpm`, `npx`, and `cargo` forms.
- **FR-008**: `isPureReadAwk` MUST skip `word.hasUnquotedGT` redirect words and reject only `>>` and `print`/`printf` file-output redirection inside awk programs, not comparison operators.
- **FR-009**: All production changes MUST remain inside `nib/session/workspace_probe.go`, obey `[NIB001]`/`[NIB002]` and `git_free_guard_test.go`, and satisfy `funlen <= 80`, `gocognit <= 30`, and the remaining `.golangci.yml` gates.

## Success Criteria

- Unit tests in `nib/session/read_budget_test.go` cover every case enumerated in FR-001 through FR-008.
- Explicit-shell-write behavior remains correct at zero read tokens: null-sink reads do not bypass, while PowerShell/cmd writes remain allowed.
- `go run ./scripts/check-go-quality.go` passes with no lint or test regressions.
