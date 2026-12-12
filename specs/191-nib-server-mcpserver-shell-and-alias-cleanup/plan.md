# Implementation Plan — Slice 191

## Technical Context

- Module: `github.com/lonegunmanb/sofa`
- Target packages: `nib/server` (21 files), `nib/mcpserver` (31 files)
- Retained domain shell: `internal/server` (5 non-test files + 18 test files)
- Transitional facades: `internal/**` real aliases (`type X = nibx.X`) onto the extracted packages
- Unchanged product surfaces: `MergeActor`, `diverge`/publication, `applyeval`, pause semantics,
  `web/**`, TLA+ specs, Dapr actor names, `.sofaplan`

## Constitution Check

- **I. Spec-First**: this directory contains `spec.md`, `plan.md`, `tasks.md`; every task is ticked
  after its verification step.
- **II. TDD**: the pre-existing `internal/server`, `internal/mcpserver` and `internal/cli` suites are
  the characterization safety net. They are moved with their subjects (generic tests → `nib/`,
  sofa-domain tests → `internal/`) and must stay green at every step; a red step is rolled back
  instead of patched forward.
- **III. Pure Core & Boundaries**: `nib/server` and `nib/mcpserver` depend on `nib/...`, `pkg/...`
  and libraries only. Domain coupling crosses consumer-owned interfaces (`Config.ForkRun`,
  `Config.DivergeNode`, `Config.ProjectNodeHCL`, `Config.StaticWorkerResolver`,
  `Config.ExtendRoutes`, `mcpserver.Service`).
- **IV. Runtime Enforcement**: epoch fencing, generation-fenced `singleflight` backend, upload
  ticket HMAC, MCP fuses and the droppable-delta WS backpressure keep their existing
  implementation and tests.
- **V. Parity**: standalone and distributed modes share the moved shell; no actor registration
  string, metric name or log field changes.
- **VI. Surgical Sizing**: two package extractions plus mechanical alias deletion; no behavioural
  fix, no `MergeActor` change, no UI work.

## Design Decisions

1. **Move the whole generic shell, keep the domain endpoints behind one callback.** `nib/server.New`
   builds the router, middleware, `/api/v1` group and the internal Dapr listener; the authenticated
   group calls `Config.ExtendRoutes(authed)` last, which is where `internal/server` mounts `/hcl`,
   `/diverge`, `/vars*` and `/fork`. Nothing in `nib/server` names a sofa domain route.
2. **Freeze the two domain payloads the shell must know.** `ForkRunRequest`/`ForkRunInput`/
   `ForkRunOutcome` and `DivergeInput` live in `nib/server/domain.go` because they are the argument
   types of the two hooks; the orchestration that fills them stays in `internal/server`.
3. **The MCP port is consumer-owned and implemented by the shell.** `mcpserver.Service` declares the
   `MCP*` methods; `nib/server/mcp_port.go` and `nib/server/mcp_write_port.go` implement them on top
   of the same orchestration the REST handlers use, so `/mcp` and `/api/v1` can never diverge.
   `Config.MCPService` allows a downstream product to substitute its own service.
4. **Build metadata is injected, never imported.** `Config.Build` carries
   `{Version string; Info func() any}`; `internal/server.New` supplies `version.Version` and wraps
   `version.Info()` in `func() any` because `internal/version.BuildInfo` is an internal type.
5. **Generic tests move with their subjects.** `log_window_internal_test.go`, `async_delete_test.go`,
   `mcp_event_observation_test.go`, `session_runtime_test.go`, `sidecar_handlers_test.go` and
   `ws_hub_test.go` moved to `nib/server`; `internal/mcpserver` (whole package) moved to
   `nib/mcpserver`. Sofa-domain suites (`diverge_test.go`, `vars_fork_test.go`,
   `server_integration_test.go`, `mcp_readonly_test.go`, …) stay in `internal/server` and exercise
   the façade, which keeps them pinned to the real domain hooks.
6. **Delete facades one package at a time, behind a build gate.** Each candidate facade is deleted,
   the tree is rewritten to `nib/...`, and `go build ./...` decides. Packages that turn out to export
   sofa-only symbols (`session` arbitration, `checkpoint`, `git`, `spec` branch primitives,
   `worker/runner`) are restored and keep real aliases instead of being forced.
7. **Preserve the default Git adapter wiring for sandbox engines.** The `init()` that installs the
   CLI `GitAdapter` fallback for `nib/sandbox/runtime` cannot move into `nib/` (it would import
   `internal/git`), so `internal/sandbox/runtime/git_default.go` stays and `internal/cli` +
   `internal/worker/runner` blank-import it. Every binary that constructs an engine keeps the
   historical default.

## Files

| Operation | Path |
| --- | --- |
| Create | `nib/server/{server,auth,handlers,log_window,state_cache,ws_hub,session_runtime,sidecar_handlers,workers_handlers,mcp_support,mcp_port,mcp_write_port,bridge,vars_helpers,domain}.go` |
| Create | `nib/server/{log_window_internal,async_delete,mcp_event_observation,session_runtime,sidecar_handlers,ws_hub}_test.go` |
| Create | `nib/mcpserver/*.go` (handler, sessions, resources, tools read/write/sidecar, event ingestor, SEP-3415 RPCs, webhook dispatcher/dialer, stdio bridge, errors, types + their tests) |
| Modify | `internal/server/{server,bridge,diverge_handlers,vars_handlers,node_config}.go` (Config + Server + New + `ExtendRoutes`, real aliases, unexported shims) |
| Delete | `internal/mcpserver/` (whole package) and 12 generic `internal/server/*.go` files |
| Delete | 39 pure-forwarding alias files across 24 `internal/` package directories |
| Modify | `internal/**`, `cmd/**`, `scripts/**`, `examples/**`, `contracts/**`, `tools/**` importers → `nib/...` |
| Create | `internal/cli/sandbox_git_default.go`, `internal/worker/runner/sandbox_git_default.go` (blank imports preserving the default Git adapter) |

## Verification Plan

1. `go build ./...` and `go vet ./...` after every deletion batch.
2. `go run ./cmd/nibboundary ./nib/...` after every package move.
3. Targeted suites: `go test ./nib/server ./nib/mcpserver ./internal/server ./internal/cli ./examples ./cmd/sofa-spec-gen -count=1`.
4. Full `go test ./... -count=1`.
5. Final gate: `go run ./scripts/check-go-quality.go` (gofmt + vet + nibboundary + full suite).
