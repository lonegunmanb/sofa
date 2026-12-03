# Implementation Plan: Single Shared Epoch Node Container, `exec` Rounds, Reaping, Container QC Tamper Guard

**Feature Directory**: `specs/057-shared-epoch-container-and-exec-runner/`

**Blueprint**: `docs/stage6/057-shared-epoch-container-and-exec-runner.md`

**Input**: `specs/057-shared-epoch-container-and-exec-runner/spec.md`

## Summary

Add a node-container lifecycle to the sandbox `Engine` (start / reap / stop), teach the
harness runtime to launch `go-plugin` harnesses inside an already-running container with
`<runtime> exec`, and rewire `WorkerRunner` so that a container-sandboxed node starts exactly
one container per epoch, reaps orphans after every round, and guards the host-side
`workspace`/`artifacts`/`imports` directories against container-mode QC writes.

## Technical Context

- **Language**: Go (`github.com/lonegunmanb/sofa`), `hashicorp/hcl/v2`,
  `github.com/lonegunmanb/golden`, `hashicorp/go-plugin v1.8.0`.
- **Touched packages**: `internal/sandbox/runtime`, `internal/harness/runtime`,
  `internal/worker/runner`, `internal/tool/runtime` (one option), `internal/worker/runner`
  skills plumbing (one field).
- **Untouched**: HCL schema/blocks, DAG planning, `golden` capabilities, host-runtime QC
  clone path, per-session legacy `ContainerRunner`.
- **Testing**: Tier 1 `go test ./...` (scripted `CmdRunner`, mock engine, scripted session
  launcher); Tier 2 `//go:build integration` against real Podman.

## Constitution Check

### I. Spec-First Delivery — PASS

`spec.md`, `research.md`, `data-model.md`, `contracts/`, `quickstart.md` and `tasks.md` are
authored before any production code, and every frozen string in `spec.md` is quoted from the
blueprint.

### II. Strict Test-Driven Development — PASS

`tasks.md` lists the failing test task before each implementation task; the Tier-1 tests are
`TestPodmanStartNodeContainerDualRoleMounts`, `TestPodmanReapProcessesKillsSpawnedProcesses`,
`TestExecContainerOpenerArgsAndConfig`,
`TestWorkerRunnerSingleNodeContainerAcrossReworkRounds`,
`TestWorkerRunnerContainerQCTamperDetection`; the Tier-2 test is
`TestWorkerRunnerIntegrationSharedNodeContainer`.

### III. Pure Core & Real-Dependency Boundaries — PASS

`internal/sandbox/runtime` keeps the container CLI behind the existing `CmdRunner` seam;
`internal/harness/runtime` keeps the process boundary behind `runner.Runner`;
`internal/worker/runner` keeps depending on the `Engine` **interface** plus new package
seams (`startNodeContainer`, `stopNodeContainer`, `reapProcesses`) that Tier 1 stubs. No
`os/exec` is introduced into a pure domain package.

### IV. Runtime Enforcement Over Prompt Trust — PASS

The QC read-only guarantee is enforced by host-side SHA-256/mode/symlink snapshots and a
hard error, never by prompt text. Reaping is a runtime action (`SIGKILL` inside the
container), not an instruction to the agent.

### V. Single-Node & Distributed Parity with End-to-End Traceability — PASS

`HostEngine`, `PodmanEngine` and `DispatchEngine` all implement the three new methods, so the
standalone and actor paths stay at parity (`HostEngine` fails closed for
`StartNodeContainer`, `DispatchEngine` routes to the container engine). The
`ExistingContainerName` field is additive, so pre-existing callers and the `merge` path keep
their behaviour.

### VI. Research-First & Surgical Task Sizing — PASS

`research.md` records the verified `go-plugin v1.8.0` start sequence and the existing
`buildRunArgs`/`prepareNestingRunArgs`/`ContainerRunner` capabilities that are reused instead
of re-implemented. The slice is split into three independently testable task groups
(sandbox engine, exec opener, worker runner wiring).

## Project Structure

```
internal/sandbox/runtime/
  spec.go            # + NodeContainerSpec, NodeContainerHandle, RoleMounts, ExistingContainerName
  podman.go          # + StartNodeContainer, ReapProcesses, StopNodeContainer, execGatekeeper
  host.go            # + fail-closed StartNodeContainer, nil-safe reap/stop
  dispatch.go        # + routing
  export_test.go     # + NodeReapScriptForTest seam
internal/harness/runtime/
  exec_runner.go     # new: ExecRunnerSpec, ExecContainerRunner, ExecClientConfig, NewExecContainerOpener
internal/worker/runner/
  types.go           # + NodeContainerTarget, exec opener seam wiring
  worker_runner.go   # + single start/stop, reaping, gatekeeper exec, container QC guard
  host_qc.go         # + containerQCGuard snapshots and frozen tamper text
  skills.go          # + ContainerSkillsRoot
internal/tool/runtime/executor.go
                     # + ContainerToolsDir option
```

## Phase Plan

1. **Phase A — Sandbox engine** (`spec.go`, `podman.go`, `host.go`, `dispatch.go`): data
   types, mount rendering, start/stop/reap, gatekeeper reuse via `exec`.
2. **Phase B — Exec opener** (`exec_runner.go`): `runner.Runner` + `AddrTranslator` +
   `ExecClientConfig`/`NewExecContainerOpener`.
3. **Phase C — Worker runner wiring**: `NodeContainerTarget`, role-scoped paths, single
   start/deferred stop, per-round reaping, container QC guard.
4. **Phase D — Verification**: `gofmt -l .`, `go vet ./...`, `go test ./... -count=1`,
   integration build/quoted run when a runtime exists.

## Risks & Mitigations

| Risk | Mitigation |
|------|-----------|
| Long-lived container leaks on error paths | `defer StopNodeContainer` under a fresh timeout context, registered immediately after a successful start |
| Windows/macOS socket cannot be bind-mounted | publish `127.0.0.1::19500` once, discover the host port, translate addresses both ways |
| `comm` containing spaces/`)` breaks reap parsing | anchor on the **last** `)` before reading `ppid`; exclude PID 1, `$$` and its ancestors |
| Container QC can write `/workspace` | host-side baselines before gatekeepers and before/after each QC round |
| Host runtime regression | `qcIsHost`-gated clone path kept byte-identical; reaping and node containers never apply to host workers |
| Existing Tier-1 suites assert the old nested-clone path | that test's container-mode assertions are updated to the shared-container behaviour with explicit justification in `research.md` R7 |
