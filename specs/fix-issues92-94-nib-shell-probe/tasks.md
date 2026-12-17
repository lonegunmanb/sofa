# Tasks: Shared `nib/session` Shell Probe Enhancements

## TDD Order

- [x] T001 Add failing `nib/session/read_budget_test.go` tests for `$null`/`nul` null sinks, `2>$null`/`2>nul`, `tee $null` explicit-write behavior, `commandBaseName` Windows separators and `.exe` normalization, and PowerShell read/write cmdlets.
- [x] T002 Add failing tests for shell unwrapping (`powershell`/`pwsh`/`cmd`, `-Command`/`-c`/`/c`, `bash --login`/`-o`, `-lc`) and `env`/`/usr/bin/env`/`timeout` prefix stripping.
- [x] T003 Add failing tests for verifier forms (`uv run`, `python`/`python3`, `go -C`, `go run -tags/-exec/-C`, `npm`/`pnpm run`, `npx vue-tsc --noEmit`, `cargo clippy`).
- [x] T004 Add failing tests for `awk` comparison vs `>>` and `print`/`printf` file-output redirection, including `2>/dev/null` and `2>$null`.
- [x] T005 Run the targeted tests and confirm they fail for the expected missing behavior.
- [x] T006 Implement `commandBaseName`, null-sink helpers, PowerShell cmdlet tables, and shell unwrapping/prefix stripping in `nib/session/workspace_probe.go`.
- [x] T007 Implement `isVerifierInvocation` helpers for `uv`, `python`, `go`, `npm`/`pnpm`, `npx`, and `cargo`.
- [x] T008 Implement the context-aware `isPureReadAwk` classifier while preserving `system(` rejection.
- [x] T009 Add an integration check in `TestCappedReadOnlyBucket_NullSinkReadsAndWrappedWrites` for `2>$null` non-writes and wrapped PowerShell/cmd writes (with `tee $null` covered in explicit-write tests).
- [x] T010 Run `gofmt`, targeted `go test ./nib/session`, `go test -race ./nib/session`, `go vet ./nib/session`, and `go run ./cmd/nibboundary ./nib/...`.
- [x] T011 Run `go run ./scripts/check-go-quality.go` and resolve any `funlen`, `gocognit`, or other hard-gate failures.
- [x] T012 Update task checkboxes, write `summary.md` in the artifact directory and `/.sofa/artifacts/summary.md`, and verify all tests/gates pass.
