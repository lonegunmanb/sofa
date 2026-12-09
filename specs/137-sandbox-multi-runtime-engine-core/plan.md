# Plan: Slice 137 — Multi-Runtime Sandbox Engine Core

**Feature**: `specs/137-sandbox-multi-runtime-engine-core/`
**Spec**: [spec.md](./spec.md) · **Tasks**: [tasks.md](./tasks.md)
**Blueprint**: `docs/stage9/137-sandbox-multi-runtime-engine-core.md`

## 1. Approach

One package (`internal/sandbox/runtime`), one new pure resolver, and one ownership ledger:

```
SandboxConfig.Runtime ──┐
explicitRuntimeBin ─────┴─► ResolveContainerBackend() ─► ContainerBackend{CLIBin, OCIRuntime,
                                                          ExtraRunFlags, RequiresDetachedExec,
                                                          SupportsRmTimeout, IsolatedKernel}
                                                                 │
        ┌────────────────────────────────────────────────────────┴───────────────┐
        ▼                                                                        ▼
 buildRunArgs(layout)                                               PodmanEngine dispatch
   run --rm [ExtraRunFlags] [--runtime <oci>] …                       ├ rememberContainer(name, backend)
   --http-proxy=false only for podman                                ├ run/exec/rm via backend.CLIBin
   network=none rejected when RequiresTCPPluginTransport               └ rm flags by SupportsRmTimeout
```

Ownership is process-wide so a second engine instance (daemon cleanup) never guesses the CLI:

```go
type PodmanEngine struct {
    RuntimeBin  string          // public, stays "podman" when unset
    explicitBin string          // "" ⇒ runtime-driven CLI, never a hard-coded podman override
    containers  map[string]ContainerBackend
}
var globalContainerBackends sync.Map // container name → ContainerBackend
```

`removeContainerWithVolumes` resolution order is pinned by the tests:

1. ledger hit (`e.containers`, then `globalContainerBackends`) → that `CLIBin` only;
2. explicit binary configured → that binary only;
3. otherwise every `podman`/`docker`/`nerdctl` on `PATH`, idempotently, and only then `nil`;
4. none on `PATH` (pure stub tests) → `e.runtimeBin()` (`"podman"`).

`gvisor` gatekeepers take the detached path **without** a `container_nesting` precondition:

```
run -d --log-driver=none --runtime io.containerd.runsc.v1 … --entrypoint /bin/sh -c <blocking script>
exec -i -w <gk.WorkingDir> <container> <cmd…>        → stdout / stderr / exit code
RemoveContainer(5s background ctx)                   ← before any host-side reconciliation
snap.reconcileAndRestore(...) / GatekeeperFailure judgement
```

## 2. Red → Green → Refactor

| Phase | Action | Evidence |
| --- | --- | --- |
| Red | Add `backend_test.go` (`TestResolveContainerBackendMatrix`, `TestRequiresTCPPluginTransport`, `TestNormalizePublishedLoopbackAddr`) and `podman_test.go` (`TestPodmanEngineMultiRuntimeDispatch`, `TestPodmanEngineGVisorStandaloneGatekeeperUsesDetachedExec`, `TestPodmanEngineCrossInstanceRemoveContainerNeverSilentlyLeaks`) | `go test ./internal/sandbox/runtime/... -count=1` fails: `undefined: ResolveContainerBackend` / `NormalizePublishedLoopbackAddr` / `RequiresTCPPluginTransport`, plus wrong CLI assertions |
| Green | `backend.go`; `spec.go` backend injection; `podman.go` ledger + dispatch + detached gatekeeper | same command passes |
| Refactor | One helper per rule (`effectiveExplicitBin`, `backendForSandbox`, `cliBinFor`, `rmArgsForBackend`, `removeContainerFromCLI`), delete the now-unused `parseHostPort` | `gofmt -s -l ./internal/sandbox/runtime` empty |

## 3. Design decisions

- **Explicit bin ≠ hard-coded podman.** `NewPodmanEngine` keeps `RuntimeBin = "podman"` for callers
  that read the field, but records `explicitBin` separately. `effectiveExplicitBin()` also honours a
  hand-constructed `&PodmanEngine{RuntimeBin: "custom"}`, so every existing test keeps working
  without changing how it builds an engine.
- **A process-wide ledger, not a package-level map only.** `e.containers` keeps per-instance
  determinism; `globalContainerBackends` is what lets a post-restart cleanup engine destroy a Kata
  MicroVM instead of accepting `podman: no such container` as success (FR-008, US5).
- **Idempotent multi-CLI fallback.** The fallback runs every *available* CLI because one runtime
  reporting `no such container` says nothing about the other two; it only returns `nil` when nothing
  reported a real error. When no CLI exists on `PATH` (stub tests, minimal workers) it degrades to
  `e.runtimeBin()` so previous single-call behaviour is preserved.
- **`-t 2` stays Podman-only** (`SupportsRmTimeout`), because `docker rm`/`nerdctl rm` reject the
  flag. Existing Podman teardown assertions (`rm -f -v -t 2`) are unchanged.
- **Detached gVisor path is unconditional for `RequiresDetachedExec`.** Gating it on
  `ContainerNesting == nil` would silently drop output for nested gVisor gatekeepers, which is the
  exact bug §2.3 of the design document documents.
- **Synchronous removal precedes reconciliation.** The `5s` background context is independent of the
  gatekeeper deadline so a timed-out gate still kills its container before the host worktree is
  inspected, eliminating the TOCTOU window.
- **`NormalizePublishedLoopbackAddr` owns address parsing.** It ignores `stderr` entirely (WSL2
  `wsl.exe` noise) and normalizes `0.0.0.0`/`[::]`/`nerdctl` arrow output to `127.0.0.1:<port>`,
  replacing the inline `parseHostPort` helper.

## 4. Verification

```bash
gofmt -s -w ./internal/sandbox/runtime
go vet ./...
go test -race ./internal/sandbox/runtime/... -count=1
go test ./... -count=1
go run ./scripts/check-go-quality.go
git diff --exit-code internal/actor/ internal/third_party/wontonsched/ internal/harness/ internal/worker/
```
