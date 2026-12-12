# Feature Specification: Extract the harness gRPC client and tool runtime into `nib`

**Feature Branch**: `181-nib-harness-runtime-and-tool-runtime`

**Created**: 2026-12-12

**Status**: Approved

**Input**: `docs/stage12/README.md`, `docs/stage12/nib-substrate-extraction-design.md`,
`docs/stage12/181-nib-harness-runtime-and-tool-runtime.md`, `.specify/memory/constitution.md`,
`scripts/check-go-quality.go`, `tools/linters/nibboundary/analyzer.go`.

## Scope

Slice 181 is one structural-before-behavioral step of the Stage 12 `nib` extraction:

1. Move every production file of `internal/harness/runtime` — the `hashicorp/go-plugin` AutoMTLS
   gRPC client (`GRPCClientOpener`, `GRPCSession`, host/container/exec runners), the pure host
   domain DTOs (`SessionConfig`, `Event`, `Capabilities`, `HarnessError`), the credential
   materializers (`MaterializeProviderConfig`, `MaterializeMCPServerConfig`,
   `MaterializeHarnessEnv`), UTF-8 frame sanitization and the structured
   `IsUnsupportedCapability` / `IsSessionNotFound` predicates — into `nib/harness/runtime`.
2. Move every production file of `internal/tool/runtime` — the `go_tool` host compiler with its
   content-addressed cache (`compiler.go`), the `external_tool` / `go_tool` executor
   (`executor.go`), the out-of-band `SOFA_TOOL_RESULT_PATH` IPC reader with its `os.OpenRoot` +
   `O_NOFOLLOW` + hard-link/FIFO guards (`ipc.go`, `ipc_unix.go`, `ipc_windows.go`), the
   sliding-window redacting stdio streamer (`stream.go`) and the `sofa_read_mcp_resource` tool
   (`mcp_resource.go`) — into `nib/tool/runtime`.
3. Move the suites of both packages with them, rewriting only import paths, so the lifted code
   stays under test in its new home.
4. Keep `internal/harness/runtime` and `internal/tool/runtime` as transition facades of **real Go
   type aliases** (`type X = nibpkg.X`), constant re-exports and function-value forwards.

Out of scope: no change to `proto/sofa/harness/v1/harness.proto`, `pkg/harnessplugin/**` or
`plugins/**`; no weakening of any out-of-band IPC guard (the 4 MiB result cap, symlink / FIFO /
hard-link rejection, `(?i)^SOFA_TOOL_` env reservation, host-root `0700` DACL); no REST/WS/MCP/CLI
payload change; no `web/**` change; no `.sofaplan` or TLA+ change; no touch of the parallel-branch
areas (`internal/daprhost`, `internal/actor/**`, `internal/actorrt`, `internal/actorspec`,
`internal/specgen`, `internal/artifact`, `internal/checkpoint`).

## Definitions

- **nib**: the domain-agnostic distributed-DAG substrate at
  `github.com/lonegunmanb/sofa/nib/...`, which must never import `sofa/internal/...`,
  `sofa/cmd/...` or `sofa/tools/...` (`[NIB001]`), including from `nib/..._test` files.
- **Real type alias**: `type X = nibpkg.X`; never `type X nibpkg.X`.
- **Facade package**: an `internal/...` package that only re-exports nib symbols.

## User Scenarios & Testing

### User Story 1 — A harness plugin boundary is reusable outside sofa (Priority: P1)

A downstream engine (`r42`) can open, drive, abort, resume, fork and close AgentHarness plugin
sessions over the AutoMTLS gRPC bidirectional `RunTurn` stream without importing `sofa/internal`.

**Acceptance**: `go list -f '{{.Imports}}' ./nib/harness/runtime` contains no `sofa/internal/...`
path, and the moved bridge/client suites (including the real `testdata/loopbackplugin` go-plugin
handshake, UTF-8 frame sanitization, session-fork and unsupported-capability mapping) pass.

### User Story 2 — Tool execution and out-of-band IPC are reusable outside sofa (Priority: P1)

A downstream engine can compile `go_tool` wrappers, execute `go_tool` / `external_tool` inside a
sandbox container or the host, read the out-of-band `SOFA_TOOL_RESULT_PATH` payload through the
hardened `os.OpenRoot` reader, and stream redacted stdio, without importing `sofa/internal`.

**Acceptance**: `go list -f '{{.Imports}}' ./nib/tool/runtime` contains no `sofa/internal/...`
path, and the moved executor / IPC / stream suites pass unchanged.

### User Story 3 — sofa behavior is preserved (Priority: P1)

Every existing sofa caller keeps compiling and behaving identically: the four external harness
plugins (`copilot`, `agy`, `codex`, `claude`) still negotiate the same protocol, tool invocation
still honours the same guards, and no JSON field, HTTP status mapping or MCP tool name changes.

**Acceptance**: `go build ./...`, `go vet ./...`, `go test ./... -count=1`, `nibboundary ./nib/...`
and `go run ./scripts/check-go-quality.go` all pass, with zero diff in the forbidden directories.

## Requirements

- **FR-001**: `nib/harness/runtime` MUST compile with only `nib/...`, `pkg/harnessplugin/...` and
  third-party/standard-library imports.
- **FR-002**: `nib/tool/runtime` MUST compile with only `nib/...`, `pkg/...` and
  third-party/standard-library imports.
- **FR-003**: `internal/harness/runtime` MUST re-export every previously exported type as a real
  alias, every exported constant as a constant re-export and every exported function as a forward
  (`var Name = nibpkg.Name`).
- **FR-004**: `internal/tool/runtime` MUST re-export every previously exported type, constant and
  function the same way, including `Issue` and every stream/IPC limit constant.
- **FR-005**: Both nib packages MUST keep their exported API, package docs, algorithm, ordering,
  timeouts and error strings byte-identical to the pre-move code.
- **FR-006**: The out-of-band IPC invariants MUST be unchanged: `DefaultMaxToolResultBytes`
  (4 MiB) cap, `O_NOFOLLOW | O_NONBLOCK` open, `Nlink != 1` rejection, `os.OpenRoot` fencing,
  `HostToolIPCRootPerm` / `ContainerToolIPCMountPerm` modes, `(?i)^SOFA_TOOL_` reservation.
- **FR-007**: The streaming redaction invariants MUST be unchanged: `8 KiB` sliding holdback,
  `16 KiB` line batch, `2 MiB` total budget, `2048` event budget, truncation notice.
- **FR-008**: `nib/...` (including `nib/..._test`) MUST NOT import `sofa/internal/...`,
  `sofa/cmd/...` or `sofa/tools/...`; the moved tests therefore import only nib equivalents.

## Key Entities

- Harness: `Opener`, `Session`, `GRPCClientOpener`, `GRPCSession`, `ContainerRunner`,
  `ExecContainerRunner`, `Capabilities`, `SessionConfig`, `Event`, `HarnessError`,
  `IsUnsupportedCapability`, `IsSessionNotFound`.
- Tool: `Executor`, `Compiler`, `ContainerExecFunc`, `ToolBinding`, `InvocationResult`,
  `MCPResourceTool`, `ToolOutputChunk`, `WithToolOutputObserver`, `RestrictHostToolIPCDir`.

## Success Criteria

- **SC-001**: `nibboundary` reports zero `[NIB001]` findings for `./nib/...`.
- **SC-002**: All existing tests pass, including the moved harness-runtime and tool-runtime suites
  (27 files: 12 harness/runtime + 15 tool/runtime, tests included).
- **SC-003**: `git status` shows no change under `web/**` or the parallel-branch directories.
- **SC-004**: Every `internal` facade declaration uses `=` aliases (no defined-type copies).
