# Plan: Slice 141 — Worker `supported_runtimes` / `nested_virt` API, CLI and Demo Projection

**Feature**: `specs/141-workers-api-and-cli-runtime-nested-virt/`
**Blueprint**: `docs/stage9/141-workers-api-and-cli-runtime-nested-virt.md`

## 1. Scope and file plan

| Action | Path | Purpose |
| :---: | :--- | :--- |
| Modify | `internal/server/workers_handlers.go` | `WorkerView.{SupportedRuntimes,NestedVirt}`, `resolveSupportedRuntimes`, `cpu.nested_virt` allow-list entry |
| Modify | `internal/server/workers_test.go` | Serialization contract for both fields, `cpu.nested_virt` pass-through, and the empty-`[]` guarantee |
| Modify | `internal/cli/workers_cmd.go` | `workerListEntry.{SupportedRuntimes,NestedVirt}`, `workerRuntimes`, `workerNestedVirt`, two new table columns |
| Modify | `internal/cli/workers_cmd_test.go` | Header assertion plus runtime / nested-virt table and JSON tests |
| Modify | `internal/uidemo/workers.go` | Demo fleet attributes restricted to sanitizer-visible keys |

Out of scope: `web/*` (slice `142`), probing (slice `136`), engine dispatch (`137`), and any
`internal/actor/*` or `internal/third_party/wontonsched` file.

## 2. Design decisions

### 2.1 Derive the typed list server-side, not in every client

`supported_runtimes` is computed in `buildWorkerView` from the raw `runtime` attribute plus
`AllowHostSandbox`. The splitter accepts both `,` and `;` because the attribute is operator-supplied
via `SOFA_WORKER_*` style metadata, and it de-duplicates through a `map[string]struct{}` before
`sort.Strings`, so the API contract is deterministic regardless of probe ordering. Returning
`[]string{}` (never `nil`) for the empty case keeps the JSON a stable array; a `nil` slice would
serialize as `null` and break `Array.isArray(...)`-style consumers in slice `142`.

`host` is folded into the same set because `allow_host_sandbox` is a first-class scheduling
capability, not a container runtime, and clients otherwise have to special-case it.

### 2.2 The sanitizer stays an allow-list

`sanitizedAttributes` is a hard security boundary: any attribute not explicitly named is dropped so
environment/credential material can never leak. Slice `141` adds exactly one literal key,
`cpu.nested_virt`; it does **not** widen to a prefix match and does not admit `cpu.cores`,
`memory.total`, `env.*` or arbitrary `*_SECRET_*` keys. `NestedVirt` is computed from the raw
registry record, not from the sanitized map, so the boolean is correct even if the sanitizer ever
tightens again.

### 2.3 CLI degrades gracefully against older servers

The CLI keeps a private JSON mirror of the envelope rather than importing `internal/server`, so its
fields are decoded independently. `workerRuntimes` prefers `supported_runtimes` and only falls back
to splitting `attributes.runtime` (adding `host` from `allow_host_sandbox`) when the field is
absent or empty; `workerNestedVirt` accepts either the typed boolean or the string attribute. This
keeps a new CLI usable against a pre-`141` control plane without a version negotiation.

### 2.4 MCP is inherited, not modified

`sofa://workers/capacity` returns the serialized `server.WorkersResponse` (`MCPWorkerCapacity`), so
the two new fields appear automatically. No `internal/mcpserver` edit is in scope; the slice
verification runs the `internal/mcpserver` package to prove the resource still parses.

### 2.5 Demo data must survive its own sanitizer

`--ui-demo` already serves through the same handlers, which means the previous fixture keys
(`host.ip`, `container.rt`, `region`, `pool`, `cuda.version`) were silently stripped and the demo
table degraded to dashes. The fixture is rewritten onto `os`/`arch`/`hostname`/`ip`/`runtime`/
`cpu.nested_virt`/`meta.*`, which both exercises the new fields and fixes the existing demo output.

## 3. TDD execution order

1. **Red** — extend `internal/server/workers_test.go` and `internal/cli/workers_cmd_test.go`;
   run `go test ./internal/server/ ./internal/cli/ -count=1` and record the compile/assert
   failures (`unknown field SupportedRuntimes`, header mismatch, missing `CPU` column alignment).
2. **Green** — implement the server projection, then the CLI columns, then the demo fixture.
3. **Refactor** — extract `resolveSupportedRuntimes`, `workerRuntimes`, `workerNestedVirt`; run
   `gofmt -s -w` on the three packages.

## 4. Verification

```
gofmt -s -l internal/server internal/cli internal/uidemo
git diff --exit-code internal/actor/ web/
go vet ./...
go test -race ./internal/server/... ./internal/cli/... ./internal/mcpserver/... -count=1
go test ./... -count=1
go run ./scripts/check-go-quality.go
```

`gofmt -l` must print nothing, the `git diff` guard must be empty, and every command must exit `0`.
