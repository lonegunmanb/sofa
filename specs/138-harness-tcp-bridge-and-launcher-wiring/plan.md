# Plan: Slice 138 — Harness TCP Bridge and Launcher Wiring

**Feature**: `specs/138-harness-tcp-bridge-and-launcher-wiring/`
**Spec**: [spec.md](./spec.md) · **Tasks**: [tasks.md](./tasks.md)
**Blueprint**: `docs/stage9/138-harness-tcp-bridge-and-launcher-wiring.md`

## 1. Approach

Four launch entry points converge on the slice-137 resolver. The transport decision is a single
boolean, `useTCP := RequiresTCPPluginTransport(hostOS, sandbox.Runtime)`, threaded through the
handshake env builder, the exec runner and the per-session container runner:

```
                     sandbox.runtime
                            │
             ResolveContainerBackend(rt, override)
                            │  CLIBin / OCIRuntime / RequiresDetachedExec
                            ▼
  ┌─────────────────────────┴───────────────────────────┐
  │ ExecContainerRunner (shared node container)         │ ContainerRunner (per-session)
  │   UseTCPPlugin ⇒ TCP 19500 + AutoMTLS               │   useTCP ⇒ -p 127.0.0.1::19500
  │   PluginToHost: 0.0.0.0/::1/::/"" → 127.0.0.1:port  │   nerdctl port → NormalizePublishedLoopbackAddr
  └─────────────────────────────────────────────────────┘
                            │
        ┌───────────────────┴───────────────────┐
        ▼                                       ▼
 worker/runner NodeContainerTarget        worker/daemon OneShotContainerRunner
   RuntimeBin = backend.CLIBin              run            (podman/docker/nerdctl/kata)
   UseTCPPlugin = publishPluginPort         run -d + exec -i + rm -f -v   (gvisor)
```

`override` normalisation is the one subtle rule: an explicit `--runtime-bin` must win, but a
caller that forwards `sandbox.runtime` verbatim (`"katacontainer"`) must **not** turn the virtual
runtime name into a binary path:

```go
override := strings.TrimSpace(runtimeBin)
if strings.EqualFold(override, strings.TrimSpace(sandboxRuntime)) {
    override = ""
}
backend, err := ResolveContainerBackend(sandboxRuntime, override)
```

gVisor keeps standard streams by starting a detached keeper and exec'ing:

```
run -d --log-driver=none --runtime io.containerd.runsc.v1 … --entrypoint /bin/sh -c <keeper>
exec -i -w <workdir> [-e K=V …] <container> <cmd…>     → stdout / stderr / exit code
rm -f  <container>     (ContainerRunner.doWait)  |  rm -f -v <container>  (OneShot defer)
```

## 2. Red → Green → Refactor

| Phase | Action | Evidence |
| --- | --- | --- |
| Red | Add `TestExecContainerRunnerLinuxIsolatedKernelUsesTCP`, `TestContainerRunnerResolvesNerdctlForKataOnLinux`, flip the `0.0.0.0:19500` case in `TestExecContainerOpenerWindowsTCP` to a positive translation, extend the `host_launcher_test.go` runtime loop with `katacontainer`/`gvisor`, add the katacontainer node-container target test, and add the kata + gVisor one-shot runner tests | `go test ./internal/harness/runtime/... ./internal/worker/...` fails: `undefined: UseTCPPlugin`, `ContainerRunner has no field Args`, `RuntimeBin = "katacontainer"` / `"gvisor"`, one-shot used `katacontainer` as the binary |
| Green | `exec_runner.go`, `container_runner.go`, `host_launcher.go`, `types.go`, `node_container.go`, `daemon.go`, `worker_cmd.go`, `server_cmd.go` | same commands pass |
| Refactor | One helper per rule: `ExecRunnerSpec.tcpMode()`, shared `buildContainerHandshakeEnv(env, useTCP)`, `execContainerArgs` reused for the gVisor `exec -i` argv, `newContainerRunner` keeper/exec split, `removeContainer` upgraded to `rm -f -v` | `gofmt -s -l ./internal/harness/runtime ./internal/worker ./internal/cli` empty |

## 3. Design decisions

- **`useTCP` is the single transport predicate.** `hostOS != "linux"` was only a proxy for "cannot
  forward AF_UNIX"; an isolated kernel on Linux has the same limitation, so every branch that
  previously tested `hostOS == "linux"` now tests `!useTCP`. `buildContainerHandshakeEnv` takes the
  boolean instead of the OS string, keeping one implementation for both runners.
- **`ContainerRunner.Args()` is exported.** The bridge tests live in the external `runtime_test`
  package; mirroring `ExecContainerRunner.Args()` keeps the new assertions possible without a new
  `export_test.go` shim and is useful for diagnostics.
- **`0.0.0.0`/`::1` are translation inputs, not passthrough.** `pkg/harnessplugin` and the Python
  handshake emit `0.0.0.0:19500`, so the exec translator must rewrite them; the port and network
  must still match exactly so malformed handshakes keep failing loudly.
- **`Kill` timeout flag is backend-driven.** `-t 2` is a Podman-only `rm` flag
  (`SupportsRmTimeout`); docker/nerdctl/Kata/gVisor get `rm -f -v`.
- **`.Output()` for `port`.** `.CombinedOutput()` mixes WSL2 proxy warnings into the mapping; the
  retry loop now reads pure `stdout` and folds `ExitError.Stderr` into the error text.
- **Keeper rollback is mandatory.** Any pipe or `Start` failure after a gVisor keeper started must
  `rm -f` it under a `5s` context, otherwise a wedged keeper leaks a Sentry container.
- **One-shot gVisor forwards `ToolIPCDir`.** Track C (`133`) made the out-of-band channel a normal
  mount; the detached keeper layout must carry it or the tool result path disappears.
- **Cobra defaults must be empty.** A non-empty default is indistinguishable from an operator
  override, so `"podman"` at the flag level would defeat `PodmanEngine`'s per-task dispatch.

## 4. Verification commands

```bash
gofmt -s -w ./internal/harness/runtime ./internal/worker ./internal/cli
git diff --exit-code internal/actor/ internal/third_party/wontonsched/
go vet ./...
go test -v -race ./internal/harness/runtime/... ./internal/worker/... ./internal/cli/... -count=1
go test ./... -count=1
go run ./scripts/check-go-quality.go
```
