# Tasks — Slice 166: REST / MCP / CLI remove pause `mode`, add `grace_seconds` / `immediate`

Red → Green → Refactor order. Tasks are ticked as they complete.

## Phase 1 — Red (failing tests first)

- [x] T1 Create `internal/server/pause_api_test.go` with the nine blueprint §3.7 REST tests.
- [x] T2 Migrate `memBackend.PauseRun`/`pauseCalls`, `server_test.go`, and the existing MCP write
      forwarding test to `none`/`immediate`/decimal-second labels.
- [x] T3 Create `internal/cli/pause_cmd_test.go` with the seven blueprint §3.7 CLI tests.
- [x] T4 Migrate `cli_apply_test.go`: rename the Ctrl+C test, assert plain `{}`, and replace the
      lifecycle `--mode` call with `--immediate`.
- [x] T5 Add the four MCP pause-tool tests and migrate the existing `mode` cases to
      `immediate:true` plus SDK `IsError` rejection.
- [x] T6 Confirm Red: targeted server/MCP/CLI tests fail for the expected old-mode behavior or
      missing new API shape.

## Phase 2 — Green (implementation)

- [x] T7 `internal/mcpserver/types.go`: replace pause `Mode` with `GraceSeconds`/`Immediate` and add
      `RunLifecycleResult.Queued`.
- [x] T8 `internal/mcpserver/tools_write.go`: add `pauseRunIn`, rewrite `pauseRunTool`, remove mode
      constants, update the exact tool description.
- [x] T9 `internal/server/mcp_write_port.go`: forward pause options and propagate resume queued.
- [x] T10 `internal/server/handlers.go`: implement the REST body/query merge, mode rejection,
      validation, and pass-through.
- [x] T11 `internal/cli/ops_cmd.go`: remove `--mode`, add `--grace`/`--immediate`, request body
      selection, usage errors, and queued-resume notice.
- [x] T12 `internal/cli/apply_cmd.go`: Ctrl+C sends a plain cooperative pause.
- [x] T13 `internal/uidemo/backend.go`: audited; the demo backend has no pause-mode assumption.
- [x] T14 Update `docs/architecture-contract.md`, `README.md`, and `readme-en.md`.
- [x] T15 Run targeted suites green.

## Phase 3 — Refactor / verification

- [x] T16 Remove all non-test `mode` pause references in backend/CLI/MCP/docs; only intentional
      negative-case tests and the Slice-167-owned `web/` callers remain.
- [x] T17 Run `go run ./scripts/check-go-quality.go`.
- [x] T18 Audit forbidden paths (`contracts/actors`, actor gen merge/registry, TLA, wontonsched);
      write `/.sofa/artifacts/summary.md`.
