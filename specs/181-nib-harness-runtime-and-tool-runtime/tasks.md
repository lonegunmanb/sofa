# Tasks: Extract the harness gRPC client and tool runtime into `nib`

**Feature**: `181-nib-harness-runtime-and-tool-runtime` | **Date**: 2026-12-12

## Phase 1 — Audit the blast radius

- [x] T001 Run `go list -f '{{.Imports}}' ./internal/harness/runtime` and confirm the only
      `sofa/...` imports are `internal/mcp`, `internal/provider`, `internal/sandbox/runtime` and
      `pkg/harnessplugin[/v1]` (all already nib alias facades / allowed `pkg/`).
- [x] T002 Run `go list -f '{{.Imports}}' ./internal/tool/runtime` and confirm the only
      `sofa/...` imports are `internal/config`, `internal/harness/runtime`, `internal/plan`,
      `internal/redact`, `internal/sandbox/runtime`, `internal/spec`, `internal/tool/gotool`,
      `internal/tool/spec` — all already nib alias facades.
- [x] T003 Confirm no pre-decoupling slice is required (no `internal/git`,
      `internal/worker/spec`, `internal/worker/runner`, `internal/actor/merge`, `internal/diverge`
      edge exists) and record the audited import sets in the plan.

## Phase 2 — Move the harness plugin client into `nib/harness/runtime`

- [x] T004 Copy `client.go`, `container_runner.go`, `exec_runner.go`, `types.go`, `utf8.go` into
      `nib/harness/runtime`.
- [x] T005 Rewrite their imports to `nib/mcp`, `nib/provider`, `nib/sandbox/runtime`; keep
      `pkg/harnessplugin` / `pkg/harnessplugin/v1` untouched.
- [x] T006 Copy the six suites (`bridge_test.go`, `bridge_integration_test.go`,
      `client_test.go`, `client_fork_test.go`, `exec_runner_test.go`, `grpc_utf8_test.go`) and
      `testdata/loopbackplugin/`; rewrite their imports to the nib equivalents
      (`nib/harness/spec`, `nib/sandbox/spec`, `nib/harness/runtime`).

## Phase 3 — Move the tool runtime into `nib/tool/runtime`

- [x] T007 Copy `compiler.go`, `executor.go`, `ipc.go`, `ipc_unix.go`, `ipc_windows.go`,
      `mcp_resource.go`, `stream.go` into `nib/tool/runtime`.
- [x] T008 Rewrite their imports to `nib/config`, `nib/harness/runtime`, `nib/plan`, `nib/redact`,
      `nib/sandbox/runtime`, `nib/spec`, `nib/tool/gotool`, `nib/tool/spec`; `Issue` stays
      `type Issue = nibspec.Issue`.
- [x] T009 Copy the nine suites (`executor_test.go`, `executor_ipc_stream_test.go`,
      `executor_host_quote_test.go`, `executor_integration_test.go`, `host_mode_test.go`,
      `ipc_internal_test.go`, `ipc_special_unix_test.go`, `ipc_timeout_unix_test.go`,
      `stream_internal_test.go`) and rewrite their imports to the nib equivalents.

## Phase 4 — Green in the new home

- [x] T010 `gofmt -l nib/harness/runtime nib/tool/runtime` is empty.
- [x] T011 `go build ./nib/harness/runtime ./nib/tool/runtime` succeeds.
- [x] T012 `go vet ./nib/harness/runtime ./nib/tool/runtime` succeeds.
- [x] T013 `go test ./nib/harness/runtime ./nib/tool/runtime -count=1` passes (real go-plugin
      loopback handshake included).

## Phase 5 — Facade and caller preservation

- [x] T014 Delete the original `internal/harness/runtime` / `internal/tool/runtime` sources and
      `testdata`.
- [x] T015 Create `internal/harness/runtime/runtime_alias.go` with real type aliases for all 33
      exported types, constant re-exports for all 36 exported constants and function forwards for
      all 18 exported functions.
- [x] T016 Create `internal/tool/runtime/runtime_alias.go` with real type aliases for all 14
      exported types (including `Issue`), constant re-exports for all 11 exported constants and
      function forwards for all 12 exported functions.
- [x] T017 `go build ./...` succeeds with zero call-site edits outside the moved packages, proving
      the facades are API-complete.

## Phase 6 — Verification

- [x] T018 `go list -f '{{.Imports}}' ./nib/harness/runtime ./nib/tool/runtime` shows no
      `sofa/internal/...`, `sofa/cmd/...` or `sofa/tools/...` path.
- [x] T019 `go run ./cmd/nibboundary ./nib/...` exits 0 with zero `[NIB001]`.
- [x] T020 `go run ./scripts/check-go-quality.go` passes end to end (gofmt, vet, nibboundary,
      `go test ./... -count=1 -p 1`).
- [x] T021 Confirm no diff under `web/**`, `proto/**`, `pkg/harnessplugin/**`, `plugins/**`,
      `internal/daprhost/**`, `internal/actor/**`, `internal/actorrt/**`, `internal/actorspec/**`,
      `internal/specgen/**`, `internal/artifact/**` or `internal/checkpoint/**`.
- [x] T022 Write the slice summary with verification evidence to `/.sofa/artifacts/summary.md`.
