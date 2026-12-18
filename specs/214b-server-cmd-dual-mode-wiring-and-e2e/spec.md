# Spec: Slice 214b — `sofa server` Dual-Mode Wiring (`--dev` Embedded vs `--nib-endpoint` External) and Dual-Mode E2E

## 1. Goal

Wire the `sofa server` entry point (`internal/cli/server_cmd.go`) for the two Stage 13
operating modes required by design section 3.3 and Iron Rule #10:

1. **Embedded single-node `--dev` mode (no `--nib-endpoint`)** — keeps the
   `sofa server --dev` zero-config single-command contract. One process mounts:
   - the `sofa` control-plane Actors (`RunActor`, `MergeActor`, `OperatorActor`,
     `ConfigActor`, `MCPJournalActor`, ...),
   - the embedded `nib` Actor host (`TaskActor`, `ProcessRegistryActor`), and
   - a co-located `nib/worker` running a `BuiltinExecutor` registered with
     `sofa.worker.v1` and `sofa.merge.v1`,
   sharing the embedded `daprd`, `state.sqlite`, `pubsub.in-memory` and `LocalStore`.
   In-process `RunActor`, `MergeActor` and `internal/server` MUST access the embedded
   `nib/server` 100% through the standard `nib/client` protocol stack — never through an
   in-memory shortcut.

2. **External cluster mode (`--nib-endpoint <url>`)** — `sofa server` acts as a pure
   control plane. It MUST NOT start a local `TaskActor`, a local `ProcessRegistryActor`
   or a local worker. It connects to the external `nib server` exclusively via
   `nib/client`. External `nib worker` processes run `sofa.worker.v1` /
   `sofa.merge.v1` through `ProcessExecutor` + `cmd/sofa-executor`.

Both modes must be proven end-to-end with a real `sofa` Run
(plan submit -> node execution -> checkpoint/artifact publication -> `SUCCEEDED`).

## 2. Non-Goals / Forbidden Areas

- MUST NOT break `sofa server --dev` single-command zero-config startup.
- MUST NOT start local `TaskActor`, `ProcessRegistryActor` or a local worker when
  `--nib-endpoint` is set.
- MUST NOT delete `sofa/internal/legacy/...` (Stage H slices `215a`–`215c`).
- MUST NOT add any in-memory bypass of `nib/client` (Iron Rule #10).
- MUST NOT introduce production test backdoors (`FAKE_GPU`, etc.).
- MUST NOT relax `.golangci.yml` gates (`funlen <= 80`, `gocognit <= 30`, etc.) or
  abuse `//nolint`.

## 3. Scope of Changes

| Action | Path | Scope |
| :---: | :--- | :--- |
| Modify | `internal/cli/server_cmd.go` | Add `--nib-endpoint`; implement embedded `--dev` co-located nib stack + `BuiltinExecutor`, and external pure-control-plane wiring; route `RunActor`/`MergeActor`/`internal/server` through `nib/client` in both modes |
| Modify | `internal/cli/server_cmd_test.go` | Unit tests asserting `--nib-endpoint` starts 0 local `TaskActor`/`ProcessRegistryActor`/worker instances and flag/help/validation behavior |
| Create | `tests/integration/sofa_dual_mode_test.go` | Real-Run end-to-end tests for embedded `--dev` and external `--nib-endpoint` (standalone `nib server` + `nib worker` + `sofa-executor` + `sofa server --nib-endpoint`) |

## 4. Core Contracts & Acceptance Criteria

1. `sofa server --dev` boots with zero configuration and completes a real `sofa` Run;
   logs/metrics/tests prove every task/decision/worker/registry call goes through
   `nib/client`.
2. `sofa server --nib-endpoint http://...` runs with 0 local `TaskActor` /
   `ProcessRegistryActor` / Worker instances and drives an external `nib server` +
   `nib worker` + `sofa-executor` through a real `sofa` Run.
3. Gates:
   - `go test ./internal/cli/... -run TestServer`
   - `go test ./tests/integration/... -run TestSofaDualMode`
   - `go run ./scripts/check-go-quality.go`
   all pass.

## 5. Iron Rule #10 Enforcement

- A single shared construction path (`nib/client.New(endpoint, token)`) supplies the
  `NibClient` to `internal/server.Config`, `run.RunOptions.NibClient` and
  `genmerge.Options.TaskClient`.
- In `--dev` mode the endpoint is the loopback address of the embedded `nib/server`
  public listener (started before the control-plane `server.Server`); in
  `--nib-endpoint` mode it is the configured external URL.
- No conditional in-process branch calls `TaskActor` or `ProcessRegistryActor` directly
  from `sofa` control-plane code.
