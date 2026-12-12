# Implementation Plan: Extract the harness gRPC client and tool runtime into `nib`

**Branch**: `181-nib-harness-runtime-and-tool-runtime` | **Date**: 2026-12-12 |
**Spec**: `specs/181-nib-harness-runtime-and-tool-runtime/spec.md`

## Summary

Pure structural extraction. Both target packages already declare only nib-able dependencies, so no
pre-decoupling step is required: `go list -f '{{.Imports}}'` shows `internal/harness/runtime`
importing `internal/mcp`, `internal/provider`, `internal/sandbox/runtime`, and
`internal/tool/runtime` importing `internal/config`, `internal/harness/runtime`, `internal/plan`,
`internal/redact`, `internal/sandbox/runtime`, `internal/spec`, `internal/tool/gotool`,
`internal/tool/spec` — every one of which is already a pure alias facade over its `nib/`
counterpart after slices 175–180.

The move therefore rewrites only import paths, copies the two suites (including
`nib/harness/runtime/testdata/loopbackplugin`), and leaves `internal/harness/runtime` /
`internal/tool/runtime` as alias facades for slice 191 to delete.

## Technical Context

**Language/Version**: Go 1.27.3

**Primary Dependencies**: `github.com/hashicorp/go-plugin` (+ `runner`), `github.com/hashicorp/go-hclog`,
`github.com/google/uuid`, `google.golang.org/grpc` (tests), `github.com/zclconf/go-cty/cty`,
`golang.org/x/sys/windows` (Windows IPC DACL), `nib/mcp`, `nib/provider`, `nib/config`, `nib/plan`,
`nib/redact`, `nib/spec`, `nib/tool/{gotool,spec}`, `nib/sandbox/{runtime,spec}`,
`nib/harness/{runtime,spec}`, `pkg/harnessplugin[/v1]`.

**Storage**: Filesystem (tool compile cache, out-of-band IPC dirs); no database.

**Testing**: Tier 1 `go test ./... -count=1 -p 1`; the moved bridge test builds and handshakes the
real `testdata/loopbackplugin` go-plugin; `integration`-tagged files move as-is.

**Target Platform**: Cross-platform Go; Unix `!windows` and `windows` IPC guards preserved.

**Project Type**: Single Go module with a public `nib` subtree.

**Performance Goals**: None; identical algorithms, buffers and ordering.

**Constraints**: `[NIB001]` one-way dependency; real aliases only; structural-before-behavioral;
no `proto/`, `pkg/harnessplugin/**`, `plugins/**` edits; no parallel-branch areas; no `web/**`.

**Scale/Scope**: 2 packages (12 production files, ~4.2k LOC production + 15 test files ~3.9k LOC),
2 new nib packages, 2 facade packages.

## Constitution Check

*GATE: Passed before implementation.*

- **I. Spec-First Delivery**: this spec/plan/tasks triple exists before code changes.
- **II. Strict TDD**: both moved suites run red→green in their new location; the harness bridge
  test exercises a real go-plugin handshake, not a mock.
- **III. Pure Core & Real-Dependency Boundaries**: the moved packages keep their existing
  `containerExec` / `CommandRunner` / `SandboxRuntime` seams; no new transport coupling is added.
- **IV. Runtime Enforcement Over Prompt Trust**: every IPC guard and redaction budget is
  byte-identical; nothing relies on prompts.
- **V. Single-Node & Distributed Parity**: host-mode and container-mode code paths move unchanged.
- **VI. Research-First & Surgical Sizing**: dependency audit done with `go list`; no behavioural
  edit is bundled into the move.

## Project Structure

```text
nib/harness/runtime/
  client.go            # Opener/Session gRPC client, materializers, error predicates
  container_runner.go  # go-plugin runner.Runner for containerized harnesses
  exec_runner.go       # go-plugin runner.Runner for `exec` into an epoch container
  types.go             # pure host domain DTOs
  utf8.go              # outgoing frame UTF-8 sanitization
  *_test.go            # moved suites + testdata/loopbackplugin
nib/tool/runtime/
  compiler.go          # go_tool wrapper generation + cached static build
  executor.go          # go_tool / external_tool execution
  ipc.go, ipc_unix.go, ipc_windows.go  # out-of-band result IPC
  stream.go            # sliding-window redacting stdio streamer
  mcp_resource.go      # sofa_read_mcp_resource tool
  *_test.go            # moved suites
internal/harness/runtime/runtime_alias.go   # real aliases + constant/function forwards
internal/tool/runtime/runtime_alias.go      # real aliases + constant/function forwards
```

## Phases

1. **Audit** — confirm both packages have nib-able dependencies only.
2. **Move** — copy production + test files and `testdata` into the two nib packages, rewriting only
   import paths.
3. **Green in nib** — `go build` / `go vet` / `go test` the two nib packages before touching
   `internal/`.
4. **Facade** — replace the `internal/` sources with alias/forward-only files and prove
   `go build ./...` still compiles every caller unchanged.
5. **Verify** — `nibboundary`, `check-go-quality`, forbidden-area diff audit, summary.
