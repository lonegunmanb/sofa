# Feature Specification: `nib/harness/runtime` & `nib/tool/runtime`

**Feature Branch**: `181-nib-harness-runtime-and-tool-runtime`

**Created**: 2026-12-12

**Status**: Approved

**Input**: `docs/stage12/README.md`, `docs/stage12/nib-substrate-extraction-design.md`,
`docs/stage12/181-nib-harness-runtime-and-tool-runtime.md`,
`docs/stage12/180-decouple-and-move-nib-sandbox-runtime.md`,
`.specify/memory/constitution.md`, `.agents/skills/golang-refactoring/SKILL.md`.

## Scope

Slice 181 is a **pure structural** Stage 12 slice. It moves the Agent-Harness transport layer and the
typed-tool execution engine into the top-level `nib/` substrate:

- `internal/harness/runtime` → `nib/harness/runtime`
- `internal/tool/runtime` → `nib/tool/runtime`

Both target packages depend on packages owned by the still-unmerged prerequisite slices `178`, `179`
and `180`, and those packages do not exist in this branch's base. Slice 181 therefore also lands the
prerequisite extraction it needs (`nib/config`, `nib/mcp`, `nib/mcp/spec`, `nib/module`,
`nib/module/spec`, `nib/variableschema`, `nib/provider`, `nib/harness`, `nib/harness/spec`,
`nib/harness/installer`, `nib/plan`, `nib/sandbox/spec`, `nib/sandbox/runtime`, `nib/tool/gotool`,
`nib/tool/spec`) exactly as specified by blueprints `178`–`180`, so that `nib/harness/runtime` and
`nib/tool/runtime` can be created with **zero** `sofa/internal/...` dependencies.

Every original `internal/` package keeps a genuine Go type-alias / forwarding facade
(`type X = nibpkg.X`) so all existing callers keep compiling unchanged until slice 191 deletes the
facades. No business logic, gRPC contract, Out-of-Band IPC limit, redaction rule, REST/WS JSON,
`.sofaplan`, MCP or Web UI behavior may change.

## Definitions

- **nib**: the extractable substrate at `github.com/lonegunmanb/sofa/nib/...`. It must never import
  `sofa/internal/...`, `sofa/cmd/...`, or `sofa/tools/...` (`[NIB001]`), including test packages.
- **Real type alias**: `type X = nibpkg.X`, never `type X nibpkg.X`.
- **Facade package**: an `internal/...` package containing only aliases, constant/variable
  re-exports, one-to-one forwards, and the transitional glue needed to keep historical defaults.

## User Scenarios & Testing

### User Story 1 — Harness transport runs from `nib/harness/runtime` (Priority: P1)

A downstream engine can open a `hashicorp/go-plugin` gRPC harness session (AutoMTLS, container and
host plugin launch, TCP plugin bridge, `RunTurn` bidirectional stream, UTF-8 sanitisation,
`IsUnsupportedCapability`/`IsSessionNotFound` predicates) without importing sofa internals.

**Acceptance**: every exported symbol of `internal/harness/runtime` is available from
`nib/harness/runtime`; the package imports only stdlib, `pkg/harnessplugin`, `nib/mcp`,
`nib/provider` and `nib/sandbox/runtime`.

### User Story 2 — Typed tool execution runs from `nib/tool/runtime` (Priority: P1)

A downstream engine can compile and execute `go_tool` / `external_tool` bodies, read Out-of-Band
`SOFA_TOOL_RESULT_PATH` results (4 MiB cap), enforce `os.OpenRoot`/`O_NOFOLLOW` symlink-FIFO-hardlink
guards, and stream redacted stdio, without importing sofa internals.

**Acceptance**: every exported symbol of `internal/tool/runtime` is available from
`nib/tool/runtime`; the package imports only stdlib, `nib/config`, `nib/harness/runtime`, `nib/plan`,
`nib/redact`, `nib/sandbox/runtime`, `nib/spec`, `nib/tool/gotool` and `nib/tool/spec`.

### User Story 3 — Existing callers and tests are untouched (Priority: P1)

Every existing `sofa` package, generated actor, CLI command, REST/WS handler, MCP tool and Web UI
flow keeps working with no code change at the call site, because the `internal/` paths still resolve
to the very same types and functions.

**Acceptance**: `go build ./...`, `go vet ./...`, `go test ./... -count=1 -p 1` and
`go run ./cmd/nibboundary ./nib/...` pass; the `-tags integration` suites keep compiling.

### Edge Cases

- A caller builds a `HostEngine`/`PodmanEngine` **without** an explicit `GitAdapter`: the historical
  git-CLI default must still be used, even though `nib/sandbox/runtime` may not import `internal/git`.
- External test packages left in `internal/...` reference test-only seams of the moved code.
- `internal/harness/runtime`/`internal/tool/runtime` test suites import other `internal/...` packages
  (for example `internal/git` and `internal/worker/spec`): those suites must remain in `internal/`.
- A moved package's tests exist as both in-package (`package X`) and external (`package X_test`) files.

## Requirements

### Functional Requirements

- **FR-001**: `nib/harness/runtime` MUST exist and expose every symbol previously exported by
  `internal/harness/runtime`.
- **FR-002**: `nib/tool/runtime` MUST exist and expose every symbol previously exported by
  `internal/tool/runtime`.
- **FR-003**: No `nib/...` package or `nib/..._test` package may import `sofa/internal/...`,
  `sofa/cmd/...`, or `sofa/tools/...` (`[NIB001]`).
- **FR-004**: Every `internal/...` facade MUST declare exported types as real aliases
  (`type X = nibpkg.X`); defined types (`type X nibpkg.X`) are forbidden.
- **FR-005**: Constants and variables MUST be forwarded by value and functions by one-to-one
  forwards, so call-site semantics are unchanged.
- **FR-006**: `nib/sandbox/runtime` MUST obtain git worktree reconciliation through a consumer-side
  `GitAdapter` interface, with a host-installed default factory, instead of importing `internal/git`.
- **FR-007**: `nib/sandbox/runtime` MUST obtain gatekeeper command templates through
  `nib/spec.GatekeeperConfig` instead of `internal/worker/spec`.
- **FR-008**: `internal/sandbox/runtime` MUST install `git.NewCLIAdapter` as the default
  `nib/sandbox/runtime` git factory so a construction without an explicit adapter keeps today's
  behaviour.
- **FR-009**: The Out-of-Band IPC limits (`4 MiB` result cap, `4 MiB+1` capped buffer), the
  `os.OpenRoot` / `O_NOFOLLOW` / `Nlink==1` guards, the `(?i)^SOFA_TOOL_` env reservation and the
  dual-layer `[REDACTED]` + `Redactor` scrubbing MUST be moved byte-for-byte, never relaxed.
- **FR-010**: `proto/sofa/harness/v1/harness.proto`, `pkg/harnessplugin/**` and `plugins/**` MUST NOT
  be modified.
- **FR-011**: `web/**`, `internal/daprhost`, `internal/actor/**`, `internal/actorrt`,
  `internal/actorspec`, `internal/specgen`, `internal/artifact` and `internal/checkpoint` MUST NOT be
  modified.
- **FR-012**: Existing test suites MUST keep running; in-package tests travel with the moved code,
  external test packages stay in `internal/` and exercise the facades.

### Key Entities

- **`nib/harness/runtime`**: `Client`, `Opener`, `GRPCClientOpener`, `ContainerRunner`,
  `ExecRunner`, `RunTurn` stream plumbing, UTF-8 sanitisers, capability/session error predicates.
- **`nib/tool/runtime`**: `Executor`, `Compiler`, `Issue`, Out-of-Band IPC reader/writers, streaming
  exec helpers, `mcp_resource` payload builders.
- **`nib/sandbox/runtime.GitAdapter`**: `StatusPaths` + `RevertPaths`, the only git surface the
  engines need.
- **Facades**: `internal/<pkg>/alias_nib.go` (real aliases + forwards).

## Success Criteria

- **SC-001**: `go run ./cmd/nibboundary ./nib/...` reports zero violations.
- **SC-002**: `go list -f '{{.Imports}}' ./nib/harness/runtime ./nib/tool/runtime` contains no
  `sofa/internal`, `sofa/cmd` or `sofa/tools` entry.
- **SC-003**: `go run ./scripts/check-go-quality.go` (gofmt + `go vet ./...` + nibboundary +
  `go test ./... -count=1 -p 1`) exits 0.
- **SC-004**: Every exported symbol of both target packages resolves through the facade with the
  identical type identity (alias, not a defined type).
- **SC-005**: No behavior change is observable in CLI output, REST/WS payloads, `.sofaplan` archives,
  MCP tool schemas, Web UI or TLA+ contracts.

## Assumptions

- Prerequisite slices `178`/`179`/`180` are delivered by this branch because they are not merged in
  the base commit; their blueprints are followed verbatim so a later merge is a no-op superset.
- The `internal/actor/gen/merge` `TestGeneratedMergeActor_SerialDispatchAndDeduplication` flake is
  pre-existing and out of scope (forbidden area, owned by a parallel branch).
