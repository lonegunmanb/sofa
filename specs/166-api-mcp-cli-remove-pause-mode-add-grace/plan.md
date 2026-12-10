# Plan — Slice 166: REST / MCP / CLI remove pause `mode`, add `grace_seconds` / `immediate`

Binding blueprint: `docs/stage10/166-api-mcp-cli-remove-pause-mode-add-grace.md`
Design source: `docs/stage10/cooperative-pause-design.md` (D1, D12, §7)

## 1. Touch list (blueprint §2)

| Op | Path | Change |
| :-: | :--- | :--- |
| Modify | `internal/server/handlers.go` | parse/merge body+query pause options, reject `mode`, validate grace/immediate, pass `grace_seconds`; resume passes through `queued` |
| Modify | `internal/server/mcp_write_port.go` | remove mode normalization; forward grace/immediate; propagate queued |
| Modify | `internal/mcpserver/types.go` | `RunLifecycleQuery.GraceSeconds`/`Immediate`; `RunLifecycleResult.Queued` |
| Modify | `internal/mcpserver/tools_write.go` | dedicated `pauseRunIn`, `pauseRunTool` validation, exact description, remove pause mode constants |
| Modify | `internal/cli/ops_cmd.go` | `--grace` / `--immediate`, no `--mode`, request body selection, queued notice |
| Modify | `internal/cli/apply_cmd.go` | Ctrl+C sends plain pause `{}` and prints cooperative notice |
| Modify | `internal/uidemo/backend.go` | remove any pause-mode assumption; keep demo resume non-queued |
| Modify | `docs/architecture-contract.md`, `README.md`, `readme-en.md` | Pause / Pause Immediate contract |
| Create | `internal/server/pause_api_test.go` | REST merge/validation/pass-through tests |
| Create | `internal/cli/pause_cmd_test.go` | CLI flags/body/usage/queued tests |
| Modify | existing server/MCP/CLI/uidemo tests | migrate removed `mode` usages exactly as blueprint §3.6 |

Deliberately untouched: `internal/actor/**`, `web/**`, `CachingBackend` logic, `contracts/actors/**`,
`internal/actor/gen/{merge,registry}/**`, `verification/tla/**`, `wontonsched/**`.

## 2. REST design

```
decode body (DisallowUnknownFields, optional empty body)
  mode unknown-field error -> fixed unsupported-mode message
  other decode error       -> invalid json body: <err>
query mode present         -> fixed unsupported-mode message
query grace/immediate      -> override body values after parse
grace <= 0                 -> invalid grace_seconds %d (must be > 0)
immediate && grace present -> immediate and grace_seconds are mutually exclusive
Backend.PauseRun(...PauseRunReq{Reason, GraceSeconds, Immediate})
```

Presence tracking uses query `Has` and body pointer fields. `immediate=false` plus grace is valid.

## 3. MCP design

- `RunLifecycleQuery` carries `RunID`, `GraceSeconds *int`, `Immediate bool`, `NoWait`, `Caller`.
- `RunLifecycleResult` adds `Queued bool` with `omitempty`.
- `pauseRunIn` contains only `run_id`, `grace_seconds`, `immediate`; the typed SDK schema therefore
  rejects `mode` before the handler with `CallToolResult{IsError:true}`.
- `pauseRunTool` validates positive grace and mutual exclusion, then calls
  `MCPPauseRun(RunLifecycleQuery{RunID, GraceSeconds, Immediate, Caller})`.
- `MCPResumeRun` copies `resp.Queued`.

## 4. CLI design

```
sofa pause <run_id> [--grace <duration> | --immediate]
  both flags             -> usageError("--immediate and --grace are mutually exclusive")
  grace changed && <= 0  -> usageError("invalid --grace %s (must be > 0)", grace)
  grace changed          -> {"grace_seconds": floor(seconds)}
  immediate              -> {"immediate": true}
  neither                -> {}
```

`apply` Ctrl+C posts to `/pause` with `{}`, keeps the 10s context and exit `130`, and prints the
blueprint success line.

## 5. TDD order

1. **Red** — add `pause_api_test.go`, `pause_cmd_test.go`, MCP pause-tool tests; migrate existing
   tests to the new contract. Run the targeted suites and confirm failure for the expected reasons
   (old `mode` behavior, missing flags, missing queued propagation).
2. **Green** — update MCP types/port/tool, REST handler, CLI commands/apply, uidemo, docs.
3. **Refactor** — remove transitional mode shims and constants, gofmt, rerun targeted suites.

## 6. Verification

```
gofmt -l internal
go vet ./...
go test ./internal/server/... ./internal/mcpserver/... ./internal/cli/... ./internal/uidemo/... -count=1
go test ./... -count=1
go run ./scripts/check-go-quality.go
```

## 7. Risks

- Query/body merge mistakes can turn `immediate=false` into a conflict; explicit presence bits keep
  false distinct from absent.
- `DisallowUnknownFields` errors are wrapped by the decoder; the body-`mode` mapping must match the
  `unknown field "mode"` text while leaving other errors prefixed with `invalid json body:`.
- `--grace 500ms` floors to zero and must be rejected before any request.
- `CachingBackend` stays a pass-through; only handler/port wiring changes.
