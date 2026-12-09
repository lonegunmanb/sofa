# Tasks — Slice 155: Expert role mounts and concurrent plugin ports

**Blueprint**: `docs/stage10/155-sandbox-multi-role-mounts-and-concurrent-ports.md`
**Spec**: `specs/155-sandbox-multi-role-mounts-and-concurrent-ports/spec.md`
**Plan**: `specs/155-sandbox-multi-role-mounts-and-concurrent-ports/plan.md`

Every story lists its failing tests (Red) before the implementation tasks (Green), followed by
the shared refactor/verification gates.

## Phase 1 — US1: expert role mounts

- [x] T001 [P] Red: `internal/sandbox/runtime/podman_test.go` — `TestPodmanEngineStartNodeContainerExpertRoleMounts` (10 expert mounts with `:ro`/`:rw` modes, `.git:ro` stays last, no expert fields ⇒ no expert mount)
- [x] T002 Green: `internal/sandbox/runtime/spec.go` — `NodeExpert1Role`/`NodeExpert2Role`, `NodeExpert1ToolIPCDir`/`NodeExpert2ToolIPCDir`, `NodeContainerSpec` `Expert1*`/`Expert2*` fields
- [x] T003 Green: `internal/sandbox/runtime/podman.go` — `BuildNodeContainerMounts` appends the expert mount table after `work`/`qc`

## Phase 2 — US2: extra plugin ports

- [x] T004 [P] Red: `internal/sandbox/runtime/podman_test.go` — `TestPodmanEngineStartNodeContainerExpertPluginPorts` (regular container `-p 127.0.0.1::19501/19502`, `ExtraHostPluginPorts` resolution, sidecar owns the publication under `container_nesting`, invalid port rejected)
- [x] T005 Green: `internal/sandbox/runtime/spec.go` — `ContainerExpert1PluginPort`/`ContainerExpert2PluginPort`, `NodeContainerSpec.ExtraPluginPorts`, `SessionMountLayout.ExtraPluginPorts` rendering, `NodeContainerHandle.ExtraHostPluginPorts`
- [x] T006 Green: `internal/sandbox/runtime/podman.go` — `NodeContainerLayout` validation/forwarding, `StartNodeContainer` extra `e.Port` + `parseHostPort` resolution
- [x] T007 Green: `internal/sandbox/runtime/sidecar.go` — shared-netns sidecar publishes every extra port

## Phase 3 — US3: exec runner and role routing

- [x] T008 [P] Red: `internal/harness/runtime/exec_runner_test.go` — `TestExecRunnerContainerPluginPort` (default 19500, `PLUGIN_MIN_PORT`/`PLUGIN_MAX_PORT` per port, bidirectional translation for 19501/19502)
- [x] T009 [P] Red: `internal/worker/runner/node_container_test.go` — `TestNodeContainerTargetRoleAndPluginPortForRole`
- [x] T010 [P] Red: `internal/worker/runner/host_launcher_test.go` — `TestContainerSessionLauncherRoutesExpertRolePorts` (expert entrypoint + container/host port through the exec opener seam)
- [x] T011 Green: `internal/harness/runtime/exec_runner.go` (+ `container_runner.go` handshake call) — `ExecRunnerSpec.ContainerPluginPort`
- [x] T012 Green: `internal/worker/runner/types.go` — `NodeContainerTarget.ExtraHostPluginPorts`, `PluginPortForRole`, role-aware `Role`, launcher propagation
- [x] T013 Green: `internal/worker/runner/node_container.go` — expert harness/role dir preparation, `ExtraHostPluginPorts` on the target, `ExtraPluginPorts: [19501,19502]` on TCP plugin transports

## Phase 4 — US4: Gatekeeper pass-output capture

- [x] T014 [P] Red: `internal/sandbox/runtime/podman_test.go` — `TestPodmanEngineRunGatekeepersCapturesPassOutputTails`
- [x] T015 [P] Red: `internal/sandbox/runtime/host_test.go` — `TestHostEngineRunGatekeepersCapturesPassOutputTails`
- [x] T016 Green: `internal/sandbox/runtime/spec.go` — `GatekeeperRunResult`, `GatekeeperRunSpec.Results`
- [x] T017 Green: `internal/sandbox/runtime/podman.go` + `host.go` — append trailing `<= 8 KiB` output on pass only

## Phase 5 — Verification and artifacts

- [x] T018 `gofmt -l internal cmd pkg` clean
- [x] T019 `go vet ./...` clean
- [x] T020 `go test ./internal/sandbox/runtime/... ./internal/harness/runtime/... ./internal/worker/runner/... -count=1` green
- [x] T021 `go test ./... -count=1` green
- [x] T022 `go run ./scripts/check-go-quality.go` exits `0`
- [x] T023 No `web/` changes, therefore no `npm run typecheck` / `npx vitest run` / `npm run build` required
- [x] T024 Write the change summary artifact (`.sofa/artifacts/summary.md`)
