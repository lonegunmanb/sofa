# Tasks: Slice 138 — Harness TCP Bridge and Launcher Wiring

**Feature**: `specs/138-harness-tcp-bridge-and-launcher-wiring/`
**Blueprint**: `docs/stage9/138-harness-tcp-bridge-and-launcher-wiring.md`
**Legend**: `TDD` = the test was written and observed **failing** before the implementation task that follows it.

## Phase 1 — Reconnaissance and spec-first artifacts

- [x] **T001** Read the authoritative blueprint (`docs/stage9/138-*.md`, Steps 1–5), the Track D
  constraints in `docs/stage9/README.md`, and §2–§4 of
  `docs/stage9/multi-runtime-sandbox-and-nested-virt-scheduling-design.md`; audited all four
  non-`PodmanEngine` container launch entry points (`newContainerRunner`, `newExecContainerRunner`,
  `NodeContainerTarget`/`ContainerSessionLauncher`, `OneShotContainerRunner`) plus the three
  `--runtime-bin` fallbacks in `internal/cli`.
- [x] **T002** Author `specs/138-harness-tcp-bridge-and-launcher-wiring/spec.md` (problem statement,
  US1–US6, FR-001..FR-014, NFR-001..NFR-003, out-of-scope) and `plan.md` (transport-predicate
  design, Red→Green→Refactor table, design decisions, verification commands).

## Phase 2 — Harness runtime bridge (Red → Green)

- [x] **T003** (TDD) `internal/harness/runtime/bridge_test.go`: `TestExecContainerRunnerLinuxIsolatedKernelUsesTCP`
  builds `ExecRunnerSpec{RuntimeBin: "nerdctl", HostOS: "linux", UseTCPPlugin: true,
  ContainerName: "c1", Entrypoint: "/.sofa/harness/work/p", HostPluginPort: 54321}` and asserts
  `Args()` carries `PLUGIN_MIN_PORT=19500`/`PLUGIN_MAX_PORT=19500`, omits `PLUGIN_UNIX_SOCKET_DIR`,
  and that `PluginToHost("tcp", "0.0.0.0:19500")` / `("tcp", "127.0.0.1:19500")` /
  `("tcp", "[::1]:19500")` all translate to `("tcp", "127.0.0.1:54321")`. Red observed:
  `unknown field UseTCPPlugin` and `0.0.0.0:19500` passed through unchanged. (FR-001..FR-003)
- [x] **T004** (TDD) `bridge_test.go`: `TestContainerRunnerResolvesNerdctlForKataOnLinux` builds a
  `SessionMountLayout` with `HostOS: "linux"`, `Sandbox{Runtime: "katacontainer", Image: "alpine",
  Network: "bridge"}`, `HostWorkspaceDir: ws`, passes `runtimeBin` `""`, and asserts the resolved
  `Args()` start with `nerdctl`, contain `--runtime`/`io.containerd.kata.v2` and `-p`/
  `127.0.0.1::19500`. Red observed: `Args` did not exist and the binary was `"katacontainer"`.
  (FR-004, FR-005, FR-008)
- [x] **T005** (TDD) `bridge_test.go`: move `{"tcp", "0.0.0.0:19500"}` out of the
  "preserved unchanged" matrix in `TestExecContainerOpenerWindowsTCP` into a positive translation
  assertion. (FR-003)
- [x] **T006** `exec_runner.go`: `ExecRunnerSpec.UseTCPPlugin`, `tcpMode()`, shared
  `buildContainerHandshakeEnv(env, useTCP)`, `ExecContainerRunner.useTCP`, and the `0.0.0.0`/`::1`
  acceptance in `PluginToHost`. (FR-001..FR-003)
- [x] **T007** `container_runner.go`: backend resolution with runtime-name override stripping,
  `useTCP` transport, `supportsRmTimeout`/`useTCP`/`detachedBeforeExec`/`execArgs` fields, the
  gVisor detached keeper + `exec -i` argv, keeper rollback on pipe/start failure and after
  `Wait()`, backend-aware `Kill`, `.Output()` + `NormalizePublishedLoopbackAddr` port lookup, and
  the exported `Args()` accessor. (FR-004..FR-008)

## Phase 3 — Worker runner wiring (Red → Green)

- [x] **T008** (TDD) `internal/worker/runner/host_launcher_test.go`: add `"katacontainer"` and
  `"gvisor"` to the container-runtime dispatch loop. Red observed: both were rejected as
  unsupported. (FR-009)
- [x] **T009** (TDD) `internal/worker/runner/node_container_test.go`:
  `TestWorkerRunnerNodeContainerTargetRoutesKataThroughNerdctl` runs a `katacontainer` sandbox with
  `HostOS: "linux"` and asserts the launched `NodeContainerTarget` has `RuntimeBin == "nerdctl"`
  and `UseTCPPlugin == true`. Red observed: `RuntimeBin == "katacontainer"`, `UseTCPPlugin` false.
  (FR-010, FR-011)
- [x] **T010** `host_launcher.go`: accept `"katacontainer"`/`"gvisor"` in
  `isContainerSandboxRuntime`. (FR-009)
- [x] **T011** `types.go`: `NodeContainerTarget.UseTCPPlugin`, backend resolution in the
  node-container branch with `UseTCPPlugin: req.NodeContainer.UseTCPPlugin || backend.IsolatedKernel`,
  and `backend.CLIBin` in the single-session fallback. (FR-010)
- [x] **T012** `node_container.go`: derive `publishPluginPort` from
  `RequiresTCPPluginTransport`, keep the socket dir only when not published, and fill the target
  with `backend.CLIBin` + `UseTCPPlugin`. (FR-011)

## Phase 4 — Daemon one-shot runner (Red → Green)

- [x] **T013** (TDD) `internal/worker/daemon/daemon_test.go`:
  `TestOneShotContainerRunnerRoutesKataThroughNerdctl` asserts the `Exec` callback receives
  `runtimeBin == "nerdctl"` and args containing `--runtime`/`io.containerd.kata.v2`. Red observed:
  `runtimeBin == "katacontainer"`. (FR-012)
- [x] **T014** (TDD) `daemon_test.go`: `TestOneShotContainerRunnerGVisorUsesDetachedExec` asserts the
  three calls are `nerdctl run -d --log-driver=none --runtime io.containerd.runsc.v1 …`,
  `nerdctl exec -i -w <workdir> … <container> <cmd…>`, `nerdctl rm -f -v <container>`, and that the
  `exec` `stdout` is returned verbatim. Red observed: a single foreground `run` with the binary
  `"gvisor"`. (FR-012)
- [x] **T015** `daemon.go`: resolve the backend in `RunOnce`, keep the foreground path for
  non-detached backends, add the gVisor `run -d` + `exec -i` + deferred `rm -f -v` path with
  `ToolIPCDir` forwarded, and upgrade `removeContainer` to `rm -f -v`. (FR-012)

## Phase 5 — CLI dynamic dispatch blocker fix

- [x] **T016** `internal/cli/worker_cmd.go` and `internal/cli/server_cmd.go`: set the
  `--runtime-bin` Cobra default to `""` with the dynamic-dispatch description and delete the three
  `if rtBin == "" { rtBin = "podman" }` fallbacks. (FR-013)

## Phase 6 — Regression and quality gates

- [x] **T017** `gofmt -s -w ./internal/harness/runtime ./internal/worker ./internal/cli` and
  `go test -race ./internal/harness/runtime/... ./internal/worker/... ./internal/cli/... -count=1`.
- [x] **T018** `go vet ./...` clean and `go test ./... -count=1` green across the repository.
  (NFR-002)
- [x] **T019** `go run ./scripts/check-go-quality.go` exits 0. (NFR-002)
- [x] **T020** Scope audit: `git diff --exit-code internal/actor/ internal/third_party/wontonsched/`,
  no `web/*` or `sidecar*.go` edits, and no new `ECDSA`/`P-256` material. (FR-014, NFR-003)
- [x] **T021** Write `/.sofa/artifacts/summary.md` with the change summary and verification evidence.
- [x] **T022** (TDD) `bridge_test.go`: `TestContainerRunnerKillSkipsRmTimeoutFlagOffPodman` drives the
  real `Kill` path against a fake container CLI and asserts podman keeps `rm -f -t 2` while
  `docker`/`nerdctl`/`katacontainer` get `rm -f`; `TestContainerRunnerPluginToHostParsesArrowPortMapping`
  asserts a nerdctl `19500/tcp -> 127.0.0.1:49152` mapping resolves to `127.0.0.1:49152` through
  `NormalizePublishedLoopbackAddr` while only `port <name> 19500` is invoked. These two cover the
  §2 table rows that the Step 1 list does not name explicitly; both are green against the shipped
  wiring. (FR-006..FR-008)
- [x] **T023** Confirm Tier 2 stays zero-dependency for `go test ./...`: `go vet -tags integration`
  is clean for `./internal/harness/... ./internal/worker/... ./internal/cli/...`, so every container
  runtime test remains behind `//go:build integration`. (NFR-001)
