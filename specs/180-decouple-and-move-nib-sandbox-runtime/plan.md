# Implementation Plan: Decouple and extract the multi-runtime sandbox engine

**Branch**: `180-decouple-and-move-nib-sandbox-runtime` | **Date**: 2026-12-12 |
**Spec**: `specs/180-decouple-and-move-nib-sandbox-runtime/spec.md`

## Summary

Pure structural extraction. First introduce two pure nib-owned declarations
(`WorkspaceGit` + `ChangedPath`, `GatekeeperConfig`) and make the sofa owners
(`internal/git`, `internal/worker/spec`) real aliases of them. Then move every production file of
`internal/sandbox/runtime` into `nib/sandbox/runtime`, rewriting only import paths and those two
type references. Leave `internal/sandbox/runtime` as an alias/forwarding façade whose constructors
keep injecting the historical `internal/git` CLI adapter default. Tests move with the engine except
the one integration file that still imports the not-yet-extracted `internal/harness/runtime`.

## Technical Context

**Language/Version**: Go 1.27.3

**Primary Dependencies**: stdlib (`os/exec`, `crypto/rsa`, `crypto/x509`, `net`, `sync`),
`github.com/google/uuid`, `nib/sandbox/spec`, `nib/harness/installer`.

**Storage**: Filesystem + container runtimes; no database.

**Testing**: Tier 1 `go test ./... -count=1 -p 1`; moved package tests; `nibboundary ./nib/...`.
The moved tests use a test-only `git` CLI `WorkspaceGit` helper so `nib/..._test` never imports
`sofa/internal/git`.

**Target Platform**: Cross-platform Go; container behaviour unchanged (Linux/macOS/Windows).

**Project Type**: Single Go module with a public `nib` subtree.

**Performance Goals**: None; identical algorithms and call ordering.

**Constraints**: `[NIB001]` one-way dependency; real aliases only; structural-before-behavioral;
no parallel-branch areas; no `web/**`; no security invariant changes.

**Scale/Scope**: 1 large package (~20 production files, ~9k LOC) + tests, 1 new nib package,
2 alias touch-ups (`internal/git`, `internal/worker/spec`), 1 facade package.

## Constitution Check

*GATE: Passed before implementation.*

- **I. Spec-First Delivery**: this spec/plan/tasks triple exists before code changes.
- **II. Strict TDD**: the engine's existing suite moves and must stay green; decoupling contracts
  are asserted by the moved tests plus compile-time interface satisfaction.
- **III. Pure Core & Real-Dependency Boundaries**: the engine already depends on CLI/OS boundaries
  through `CommandRunner` / `StreamCommandRunner`; the new `WorkspaceGit` narrows the Git boundary.
- **IV. Runtime Enforcement Over Prompt Trust**: no sandbox/mTLS/GPU invariant is touched.
- **V. Single-Node & Distributed Parity**: same host/container routing code, only relocated.
- **VI. Research-First & Surgical Sizing**: audited with `go list`; only the two known coupling
  edges are inverted before the move.

## Project Structure

```text
nib/sandbox/runtime/            # moved engine (production) + moved tests
  backend.go dispatch.go host.go podman.go sidecar.go sidecar_tls.go
  spec.go stream.go devices.go capped_buffer.go utf8.go
  workspace.go                  # WorkspaceGit + ChangedPath
  gatekeeper.go                 # pure GatekeeperConfig DTO
  *_test.go                     # moved suites + test-only git CLI adapter
internal/sandbox/runtime/
  runtime_alias.go              # real aliases + forwarding + sofa git defaults
  multi_runtime_integration_test.go  # stays: imports internal/harness/runtime (slice 181)
  testdata/capprobeplugin/      # stays with that integration test
internal/git/pathmatch.go       # ChangedPath becomes an alias
internal/worker/spec/gatekeeper.go  # GatekeeperConfig becomes an alias
```

## Phases

1. **Decouple** — add `workspace.go` and `gatekeeper.go` to `nib/sandbox/runtime`; alias
   `ChangedPath` in `internal/git` and `GatekeeperConfig` in `internal/worker/spec`.
2. **Move** — relocate production files, rewrite only imports/type references.
3. **Facade** — alias/forward every exported symbol; keep sofa git default injection.
4. **Tests** — move suites (test-only git adapter), keep only the harness-runtime integration file.
5. **Verify** — build/vet/tests/nibboundary/check-go-quality and forbidden-area diff audit.
