# Tasks — Slice 191

## Phase 1 — Characterization safety net

- [x] T001 Read `docs/stage12/README.md`, `docs/stage12/nib-substrate-extraction-design.md` and the
      slice 191 blueprint; record the baseline (`go build ./...`, `go vet ./...`, existing
      `internal/server` / `internal/mcpserver` suites green).
- [x] T002 Inventory every symbol `internal/server` and `internal/mcpserver` expose and classify it
      as generic substrate or sofa domain (fork/diverge/HCL projection/variables/plan-archive
      cache/Build metadata/`BranchAnchorer`).

## Phase 2 — Extract `nib/mcpserver`

- [x] T003 Move the whole `internal/mcpserver` package (31 files, tests included) to
      `nib/mcpserver` and rewrite imports to `nib/...`.
- [x] T004 Define the consumer-owned `mcpserver.Service` port and the frozen query/result DTOs so the
      package never imports `internal/server`.
- [x] T005 Route `sofa_fork_run` / `sofa_diverge_node` to `Service` methods only, keeping the fuse
      and lineage checks in the substrate and the orchestration in the product.
- [x] T006 `go run ./cmd/nibboundary ./nib/mcpserver/...` clean; `go test ./nib/mcpserver/`
      green (MCP read/write/sidecar, SEP-3415 events, webhooks).

## Phase 3 — Extract `nib/server`

- [x] T007 Move the generic shell sources (`server.go`, `auth.go`, `handlers.go`, `log_window.go`,
      `state_cache.go`, `ws_hub.go`, `session_runtime.go`, `sidecar_handlers.go`,
      `workers_handlers.go`, `mcp_support.go`, `mcp_port.go`, `mcp_write_port.go`,
      `vars_helpers.go`) into `nib/server` and rewrite imports to `nib/...`.
- [x] T008 Introduce the `Config` seams `MCPService`, `Build`, `ForkRun`, `DivergeNode`,
      `ProjectNodeHCL`, `StaticWorkerResolver` and `RouterExtension` (`ExtendRoutes`).
- [x] T009 Freeze the hook payloads in `nib/server/domain.go` and implement
      `MCPListRuns`…`MCPSidecarReset` on `nib/server.Server` so `mcpserver.Service` is satisfied by
      the shell itself.
- [x] T010 Move the generic tests (`log_window_internal_test.go`, `async_delete_test.go`,
      `mcp_event_observation_test.go`, `session_runtime_test.go`, `sidecar_handlers_test.go`,
      `ws_hub_test.go`) to `nib/server`.
- [x] T011 `go run ./cmd/nibboundary ./nib/server/...` clean; `go test ./nib/server/` green.

## Phase 4 — Rebuild `internal/server` as the domain extension

- [x] T012 Reduce `internal/server/server.go` to `Config{nibserver.Config; BranchAnchorer}`,
      `Server{*nibserver.Server; cfg; planVars*; planArchive*}` and `New`, wiring `Build`,
      `StaticWorkerResolver`, `ForkRun`, `DivergeNode`, `ProjectNodeHCL` and `ExtendRoutes`.
- [x] T013 Mount `/runs/{run_id}/nodes/{node_id}/hcl`, `POST .../diverge`, `/vars*` and
      `POST /runs/{run_id}/fork` from `extendPublicRoutes`.
- [x] T014 Re-export every moved type with a real alias (`type X = nibserver.X`) plus const/var
      forwards — no defined types, no copied method bodies.
- [x] T015 Keep `internal/server/bridge.go` as the unexported shim surface onto the nib bridges
      (including `ErrInvalidUploadTicket`).
- [x] T016 Delete `internal/mcpserver` and the 12 generic `internal/server/*.go` sources.
- [x] T017 `go test ./internal/server/ -count=1` green against the façade.

## Phase 5 — Alias-facade cleanup

- [x] T018 Delete the 39 pure-forwarding alias files that turned into empty facades; 24 `internal/`
      package directories disappear (`actor/mcpjournal`, `actor/registry`, `actor/relay`, `actorrt`,
      `actorspec`, `blob`(+`presigned`,`s3`), `config`, `daprhost`, `devicehealth`,
      `harness/{installer,runtime,spec}`, `mcp/spec`, `mcpserver`, `module/spec`, `plan`,
      `protocol`, `provider`, `redact`, `sysinfo`, `worker/daemon`).
- [x] T019 Repoint every importer in `internal/**`, `cmd/**`, `scripts/**`, `examples/**`,
      `contracts/**` and `tools/**` to `github.com/lonegunmanb/sofa/nib/...`.
- [x] T020 Keep real aliases only in the packages that still own sofa-only symbols (`session`,
      `spec`, `git`, `action/runtime`, `worker/runner`) and prune the declarations nothing
      references any more (`internal/spec`: `ToleratesAll`, `ValidateTaintToken`).
- [x] T021 Relocate the test-only stragglers with their subjects: `internal/harness` →
      `nib/harness`, `internal/harness/installer|runtime` → `nib/harness/...`, `internal/module` →
      `nib/module`, `internal/plan` → `nib/plan`.
- [x] T022 Update the specgen generator and fixtures so generated code imports
      `nib/{actorspec,actorrt,protocol}` instead of the deleted `internal/` paths.
- [x] T023 Preserve the default `GitAdapter` wiring: keep `internal/sandbox/runtime/git_default.go`
      and blank-import it from `internal/cli` and `internal/worker/runner`.
- [x] T024 Point `scripts/install-local-plugins.go` at `nib/sandbox/runtime`.

## Phase 6 — Verification

- [x] T025 `gofmt -l .` empty outside `web/`.
- [x] T026 `go build ./...` green.
- [x] T027 `go vet ./...` green (no "no non-test Go files" notices).
- [x] T028 `go run ./cmd/nibboundary ./nib/...` reports zero diagnostics.
- [x] T029 `go test ./nib/... ./internal/server/... ./internal/cli/... ./cmd/sofa-spec-gen/... ./examples/ -count=1`
      green.
- [x] T030 `go test ./... -count=1` green.
- [x] T031 `go run ./scripts/check-go-quality.go` exits 0.
- [x] T032 Write `/.sofa/artifacts/summary.md` with the factual evidence.
