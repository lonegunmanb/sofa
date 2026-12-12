# Tasks — Slice 181

TDD order: every moved package carries its existing tests into `nib/`, so the red/green cycle for
this structural slice is the *moved* test suite (red when the new import path cannot compile, green
after the copy/decuple/facade steps), plus the facade-level suites that stay in `internal/`. All
tasks are complete and verified.

## Phase 1 — Shared DTOs (removes the two forbidden `nib` edges)

- [x] T001 Confirm `nib/config`, `nib/plan`, `nib/provider`, `nib/mcp`, `nib/module`,
      `nib/variableschema`, `nib/sandbox/*`, `nib/tool/*`, `nib/harness*` do not exist in the base
      and that `internal/harness/runtime` + `internal/tool/runtime` transitively require them.
- [x] T002 Add `nib/spec/changed_path.go` (`ChangedPath`) and make `internal/git` declare
      `type ChangedPath = nibspec.ChangedPath`.
- [x] T003 Add `nib/spec/gatekeeper.go` (`GatekeeperConfig` + `Clone`) and make
      `internal/worker/spec` declare `type GatekeeperConfig = nibspec.GatekeeperConfig`.
- [x] T004 `go build ./internal/git ./internal/worker/spec ./nib/spec` green (alias identity proven by
      the unchanged `internal/git` and `internal/worker` test suites).

## Phase 2 — Move prerequisite packages (blueprints 178–180)

- [x] T005 Copy `internal/config`, `internal/mcp`, `internal/mcp/spec`, `internal/module`,
      `internal/module/spec`, `internal/variableschema`, `internal/provider` into `nib/`.
- [x] T006 Copy `internal/harness`, `internal/harness/spec`, `internal/harness/installer`,
      `internal/plan`, `internal/sandbox/spec`, `internal/tool/gotool`, `internal/tool/spec` into `nib/`.
- [x] T007 Copy `internal/sandbox/runtime` into `nib/sandbox/runtime`.
- [x] T008 Rewrite `internal/third_party/wontonsched` → `nib/sched` and rename the `wontonsched.`
      qualifier to `sched.` inside the copied files.
- [x] T009 Point `nib/module/spec` at `nib/artifact.ValidateSafeLabel` instead of
      `internal/worker/spec`.

## Phase 3 — Decouple `nib/sandbox/runtime` (blueprint 180)

- [x] T010 Add `nib/sandbox/runtime/git_adapter.go`: narrow `GitAdapter` interface
      (`StatusPaths`, `RevertPaths` over `nib/spec.ChangedPath`) plus
      `SetDefaultGitAdapterFactory`.
- [x] T011 Replace `git.Adapter` / `git.NewCLIAdapter(...)` in the engines with `GitAdapter` /
      `defaultGitAdapter()`, and `workerspec.GatekeeperConfig` with `corespec.GatekeeperConfig`.
- [x] T012 Promote the three `export_test.go` seams to documented accessors in
      `nib/sandbox/runtime/test_seams.go` and add `internal/sandbox/runtime/export_seams_test.go`
      forwarding the old `…ForTest` names (zero churn in existing tests).
- [x] T013 Add `internal/sandbox/runtime/git_default.go`: `init()` registers
      `git.NewCLIAdapter(git.CLIAdapterOptions{})` as the default nib factory so every construction
      without an explicit adapter keeps today's behaviour.

## Phase 4 — Move the slice-181 target packages

- [x] T014 Copy `internal/harness/runtime` into `nib/harness/runtime` (gRPC client, container/exec
      runners, UTF-8 sanitisers, capability/session predicates).
- [x] T015 Copy `internal/tool/runtime` into `nib/tool/runtime` (compiler, executor, Out-of-Band IPC,
      streaming helpers, MCP resource builders).
- [x] T016 Verify `go list -f '{{.Imports}}' ./nib/...` shows no `sofa/internal`, `sofa/cmd` or
      `sofa/tools` entry and `go run ./cmd/nibboundary ./nib/...` reports zero violations.

## Phase 5 — Facades and test placement

- [x] T017 Move in-package (`package X`) test files with the implementation; keep external
      (`package X_test`) suites in `internal/` as the facade-level safety net.
- [x] T018 Delete the moved `internal/` implementation files for all 17 packages.
- [x] T019 Generate `internal/<pkg>/alias_nib.go` for all 17 packages: real type aliases, constant and
      variable forwards, function forwards.
- [x] T020 Fix the generator to also emit chained aliases for symbols that are already aliases in nib
      (for example `toolruntime.Issue = nibspec.Issue`).

## Phase 6 — Verification

- [x] T021 `gofmt` the touched tree (including pre-existing `nib/sysinfo` and `nib/devicehealth`
      formatting drift that blocked the gate).
- [x] T022 `go build ./...` and `go vet ./...` green.
- [x] T023 Targeted tests green: `./nib/...`, `./internal/sandbox/...`, `./internal/tool/...`,
      `./internal/harness/...`, `./internal/plan/...`, `./internal/provider/...`,
      `./internal/module/...`, `./internal/variableschema/...`, `./internal/mcp/...`.
- [x] T024 `go run ./cmd/nibboundary ./nib/...` reports zero `[NIB001]` violations.
- [x] T025 Full gate `go run ./scripts/check-go-quality.go` green
      (gofmt + `go vet ./...` + nibboundary + `go test ./... -count=1 -p 1`).
- [x] T026 Remove the temporary code-motion tool and write `/.sofa/artifacts/summary.md`.
