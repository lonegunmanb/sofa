# Feature Specification — Slice 155: Sandbox multi-role expert mounts and non-Linux concurrent plugin ports

**Feature directory**: `specs/155-sandbox-multi-role-mounts-and-concurrent-ports/`
**Status**: Implemented by this slice
**Blueprint**: `docs/stage10/155-sandbox-multi-role-mounts-and-concurrent-ports.md` §1–§3 (verbatim authority)
**Upstream**: `docs/stage10/README.md` (contract 5), `docs/stage10/qc-duo-review-arbitration-design.md` §4
**Follow-up slices**: 156 (parallel `expert1`/`expert2` execution), 157 (`DecisionKindArbitration`), 158 (arbitration resume)

## 1. Summary

Stage 10 runs two independent read-only expert sessions (`expert1`, `expert2`) inside the same
`WorkerRunner` host/container as the existing `work` and `qc` roles. This slice delivers the
sandbox plumbing only:

- two new role constants (`expert1`, `expert2`) and their tool-IPC directories;
- two new container plugin ports (`19501`, `19502`) and an `ExtraPluginPorts` rendering path for
  regular node containers and `container_nesting` sidecars;
- per-role `Expert1*`/`Expert2*` directory mounts appended only when configured, so an
  `arbitrator`-free node renders byte-identical container argv;
- `ExecRunnerSpec.ContainerPluginPort` so the go-plugin handshake (`PLUGIN_MIN_PORT` /
  `PLUGIN_MAX_PORT`) and the bidirectional address translation bind the role's own port;
- `NodeContainerTarget.Role` / `PluginPortForRole` routing and `ContainerSessionLauncher`
  propagation of the role's container/host port;
- Gatekeeper pass-output capture (`GatekeeperRunSpec.Results`) so a later arbitration can quote
  the last real Gatekeeper output, without changing `Engine.RunGatekeepers`.

Zero new Actors, zero scheduler change, zero `internal/actor/*`, `internal/session/*` or
`web/*` change. `WorkerRunner.Run`'s QC loop stays untouched (slice 156).

## 2. User stories

### US1 — Expert roles are first-class mount roles

**As** the shared node container **I want** `expert1`/`expert2` role trees mounted exactly like
`work`/`qc` **so that** two read-only experts never share harness, skills, tools, session-store or
tool-IPC state with Work or QC.

**Acceptance**
- `NodeExpert1Role == "expert1"`, `NodeExpert2Role == "expert2"`,
  `NodeExpert1ToolIPCDir == "/.sofa/tool-ipc/expert1"`, `NodeExpert2ToolIPCDir == "/.sofa/tool-ipc/expert2"`.
- For each configured `Expert1HarnessDir|SkillsDir|ToolsDir|SessionStoreDir|ToolIPCDir` the container
  receives `/.sofa/harness/expert1:ro`, `/.sofa/skills/expert1:ro`, `/.sofa/tools/expert1:ro`,
  `/.sofa/session-store/expert1:rw`, `/.sofa/tool-ipc/expert1:rw`; `Expert2*` is symmetric.
- Empty expert fields add no mount, so a node without `qc.arbitrator` produces the exact same
  argv as before this slice (existing tests stay green unmodified).

### US2 — Non-Linux hosts run both experts concurrently

**As** a Windows/macOS host **I want** dedicated loopback plugin ports `19501`/`19502`
**so that** `expert1` and `expert2` plugins never collide on `19500` (`EADDRINUSE`).

**Acceptance**
- `ContainerExpert1PluginPort == 19501`, `ContainerExpert2PluginPort == 19502`.
- With `PublishPluginPort` and `ExtraPluginPorts`, the regular container appends
  `-p 127.0.0.1::<port>` per extra port; with `container_nesting` the sidecar that owns the shared
  network namespace appends them instead (the primary container never duplicates a mapping).
- `PodmanEngine.StartNodeContainer` resolves each extra mapping through `Engine.Port` +
  `parseHostPort` and reports `NodeContainerHandle.ExtraHostPluginPorts map[int]int`.
- An extra port outside `1..65535` is rejected before it can reach the runtime argv.

### US3 — The exec launcher binds the role's port and entrypoint

**As** an expert session **I want** the go-plugin handshake pinned to my role's port **so that**
the host dials `127.0.0.1:<published expert port>` and addresses translate both ways.

**Acceptance**
- `ExecRunnerSpec.ContainerPluginPort` defaults to `19500` when zero (all existing call sites keep
  their behaviour) and injects `PLUGIN_MIN_PORT`/`PLUGIN_MAX_PORT` with that port.
- `PluginToHost`/`HostToPlugin` translate against `ContainerPluginPort`, preserving the frozen
  host-alias set (`127.0.0.1`, `0.0.0.0`, `::`, `::1`, empty).
- `NodeContainerTarget.Role("expert1")`/`Role("expert2")` return the expert roles, and
  `PluginPortForRole` maps `work|qc → (19500, HostPluginPort)`,
  `expert1 → (19501, ExtraHostPluginPorts[19501])`, `expert2 → (19502, ExtraHostPluginPorts[19502])`.
- `ContainerSessionLauncher.Launch` resolves the role entrypoint
  (`/.sofa/harness/expert1/<binary>`) and passes the role's `ContainerPluginPort`/`HostPluginPort`.

### US4 — Passing Gatekeeper output is capturable

**As** an arbitration expert **I want** the last passing Gatekeeper output tail **so that** I can
judge QC's rejection against real evidence.

**Acceptance**
- `GatekeeperRunSpec.Results *[]GatekeeperRunResult` is optional; `nil` keeps today's behaviour and
  `Engine.RunGatekeepers`'s signature is unchanged (`DispatchEngine` forwards unchanged).
- When non-nil, `PodmanEngine` and `HostEngine` append one `GatekeeperRunResult{Name, ExitCode,
  OutputTail}` after each gatekeeper that passes, with `OutputTail` bounded to the trailing 8 KiB.
- A failing/timed-out gatekeeper appends nothing.

## 3. Out of scope / guard rails

- `WorkerRunner.Run` QC loop, arbitration routing, prompt construction: slices 154/156.
- `internal/actor/*`, `internal/session/*`, `web/*`: untouched.
- Existing single-port `19500` publication and `work`/`qc` role mounts: unchanged.
- Host-mode (`runtime = "host"`) expert workspace clones: slice 156.
