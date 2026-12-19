# Tasks: Enable `gocritic` Linter

- [x] T001 Add `gocritic` with `deferInLoop` to `.golangci.yml` and exclude `assignOp` only on root `^contracts/actors/`.
- [x] T002 Fix `exitAfterDefer` in `cmd/sofa-ui-demo/main.go`.
- [x] T003 Fix `deferInLoop` in `internal/mcpserver/resources.go` via helper extraction.
- [x] T004 Fix `appendAssign` in `internal/diverge/merge_eval.go`, `internal/mcpserver/mcpserver_write_test.go`, `internal/plan/plan_test.go`.
- [x] T005 Fix `ifElseChain` in `internal/applyeval/context.go`, `internal/legacy/node/actor.go`, `internal/server/handlers.go`.
- [x] T006 Fix `dupBranchBody` in `internal/worker/runner/skills.go`.
- [x] T007 Fix `offBy1` in `internal/cli/workers_cmd_test.go`.
- [x] T008 Fix `mapKey` in `internal/sandbox/runtime/backend_test.go`.
- [x] T009 Fix `deprecatedComment` in `internal/actor/merge/types.go`.
- [x] T010 Fix `unlambda` in `internal/action/runtime/tool_handler_test.go`, `internal/actor/run/dynamic_parallelism_internal_test.go`, `nib/sysinfo/ip.go`, `nib/sysinfo/ip_test.go`.
- [x] T011 Fix errcheck/ineffassign in `tests/integration/sofa_dual_mode_test.go`.
- [x] T012 Fix unused tagged helper in `tests/chaos/outbox_contract_test.go` (move to chaos-tagged test file).
- [x] T013 Resolve `gocognit` in `contracts/actors/merge_spec.go` and staticcheck `QF1001` in `contracts/actors/publication_spec.go` without changing generated artifacts.
- [x] T014 Remove defer-in-loop rule #6 from `.agents/skills/golang-safety/SKILL.md` and renumber.
- [x] T015 Run `golangci-lint run ./...`, targeted tests, and `sofa-spec-gen` checks; write `summary.md`.
