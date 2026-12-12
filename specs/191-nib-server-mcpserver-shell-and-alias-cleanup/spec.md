# Feature Specification — Slice 191: `nib/server` + `nib/mcpserver` extraction and alias cleanup

## Summary

Extract the domain-agnostic control-plane HTTP/WebSocket shell into
`github.com/lonegunmanb/sofa/nib/server`, extract the generic MCP Streamable HTTP / SEP-3415
surface into `github.com/lonegunmanb/sofa/nib/mcpserver`, and delete the pure-forwarding
transitional type-alias facades that slices 175–190 left behind in `internal/`. No observable
`sofa` behaviour may change: CLI output, REST/WS JSON, `.sofaplan`, MCP tool names and arguments,
SEP-3415 events/webhooks, the Web UI and the TLA+ contracts stay byte-identical.

## Goals

- `nib/server` owns the generic REST/WS shell: Run/Node/Decision/Artifact/Workers/Sidecar-Ask
  routes, the generation-fenced `singleflight` `CachingBackend`, `WSHub` with `?topics=` filtering
  and droppable-delta backpressure, `ArtifactPreviewCSP` widget isolation, `StopPublic` graceful
  drain and the internal Dapr callback listener.
- `nib/mcpserver` owns the generic MCP surface: Streamable HTTP `/mcp`, session bookkeeping,
  resources, the read/write/sidecar tool families, the `MCPEventJournalActor`-backed
  `EventIngestor` and the contiguous-watermark SEP-3415 webhook dispatcher.
- Both packages import only `nib/...`, `pkg/...`, the standard library and third-party modules —
  never `sofa/internal/...`, `sofa/cmd/...` or `sofa/tools/...`, including tests
  (`nibboundary ./nib/...` is clean).
- `internal/server` keeps only sofa-specific domain work: `/runs/{run_id}/nodes/{node_id}/hcl`,
  `POST .../diverge`, the `/vars*` family, `POST /runs/{run_id}/fork`, the plan-variable and
  plan-archive caches, node-config projection and the deployment version string.
- Every `internal/...` type that now lives in `nib/...` is re-exported with a **real** Go type alias
  (`type X = nibx.X`), never a defined type (`type X nibx.X`).
- Obsolete pure-forwarding alias packages are deleted, and every importer in `internal/**`,
  `cmd/**`, `scripts/**`, `examples/**`, `contracts/**` and `tools/**` imports `nib/...` directly.

## Non-Goals

- No change to `web/**`.
- No change to `MergeActor` business semantics, `diverge`/publication state machines, TLA+ specs or
  Dapr actor type names / persisted state keys.
- No change to any REST URL, HTTP status code, JSON field name, WebSocket event shape or MCP tool
  name/parameter contract.
- Packages that still own sofa-only symbols stay in `internal/` (`session` duo-review arbitration,
  `checkpoint`, `git`, `spec` branch primitives, `worker/runner`, `planner`, `applyeval`, …); only
  their generic parts are reachable through `nib/`.

## User Stories

### US1 — Generic control-plane shell in the substrate

As a downstream consumer (e.g. `r42`), I can import `nib/server`, supply a `nib/server.Config` and
get a working REST/WebSocket control plane for my own DAG engine without importing any
`sofa/internal` package.

Acceptance:
- `go list -deps ./nib/server` contains no `github.com/lonegunmanb/sofa/internal|cmd|tools`.
- `Config.ExtendRoutes` mounts domain endpoints inside the authenticated `/api/v1` group; `sofa`
  uses it for `/hcl`, `/diverge`, `/vars*` and `/fork`.
- `Config.ForkRun`, `Config.DivergeNode`, `Config.ProjectNodeHCL` and
  `Config.StaticWorkerResolver` are the only domain hooks; a nil hook degrades to the documented
  "orchestration unavailable" answer instead of panicking.
- `Config.Build` lets the embedding product inject `version.Version` / `version.Info()`.

### US2 — Generic MCP + SEP-3415 surface in the substrate

As a downstream consumer I can import `nib/mcpserver`, implement its consumer-owned
`mcpserver.Service` port and serve Streamable HTTP `/mcp` plus `events/list`, `events/poll`,
`events/stream` and webhook subscriptions.

Acceptance:
- `go list -deps ./nib/mcpserver` contains no `github.com/lonegunmanb/sofa/internal|cmd|tools`.
- `nib/server.Server` satisfies `mcpserver.Service` (the `MCP*` methods in `mcp_port.go` /
  `mcp_write_port.go`), so the default `Config.MCPService` is the shell itself.
- Domain orchestration behind `sofa_fork_run` / `sofa_diverge_node` reaches the product only through
  `Config.ForkRun` / `Config.DivergeNode`.

### US3 — Only real aliases survive in `internal/`

As a maintainer I can read `internal/<pkg>` and see either genuine sofa code or a real alias onto
`nib/`, never a wrapper with copied semantics or a forwarding function body that could drift.

Acceptance:
- No `type X nibpkg.X` (defined-type) declarations anywhere.
- Pure-forwarding alias packages are gone; the remaining alias declarations are reference-counted and
  only the ones still used by same-package code stay.
- `gofmt -l .`, `go vet ./...`, `go build ./...`, `go test ./... -count=1`,
  `go run ./cmd/nibboundary ./nib/...` and `go run ./scripts/check-go-quality.go` are green.

## Observable behaviour to preserve (pinned by existing tests)

| Surface | Pinned by |
| --- | --- |
| Run/Node/Decision/Vars/Fork REST JSON | `internal/server/*_test.go`, `nib/server/*_test.go` |
| WebSocket event fan-out, `?topics=`, backpressure | `nib/server/ws_hub_test.go`, `internal/server/server_integration_test.go` |
| MCP read/write/sidecar tools, quota errors, `no-cache` | `nib/mcpserver/*_test.go`, `internal/server/mcp_*_test.go` |
| SEP-3415 events + webhooks (HMAC, gap envelope) | `nib/mcpserver/sep3415_*_test.go`, `nib/mcpserver/webhook_test.go` |
| Sidecar-ask REST/WS | `nib/server/sidecar_handlers_test.go`, `internal/server/node_session_details_test.go` |
| Worker taints + placement rejections | `nib/server/workers_handlers.go` tests, `internal/server/workers_test.go` |
| CLI end-to-end | `examples/`, `cmd/sofa-spec-gen/` |

## Success Metrics

- `nibboundary ./nib/...`: 0 diagnostics.
- `go test ./... -count=1`: all packages pass (single pre-existing 5 ms actor-timing budget test is
  load-sensitive; passes in isolation and on rerun).
- `go run ./scripts/check-go-quality.go`: exit 0.
- `gofmt -l .`: empty outside `web/`.
