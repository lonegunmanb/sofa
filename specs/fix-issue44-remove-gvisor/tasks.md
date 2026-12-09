# Tasks: Remove the gVisor runtime (Issue #44)

**Feature Directory**: `specs/fix-issue44-remove-gvisor/`

All tasks are complete and verified (`go run ./scripts/check-go-quality.go` and the `web/` suite both
pass).

## Phase 1 — Schema & scheduler demand (FR-1, FR-2, FR-3)

- [x] T001 `internal/sandbox/spec/schema.go`: delete `GVisorRuntime`; narrow
      `IsIsolatedKernelRuntime` to `katacontainer`; drop `gvisor` from the `sandbox.runtime` and
      `container_nesting` switches; rewrite both enum errors to
      `podman, docker, nerdctl, katacontainer, kirk` / `podman, docker, nerdctl, or katacontainer`.
- [x] T002 `internal/sandbox/spec/demand.go`: drop `GVisorRuntime` from the implicit scheduler
      `runtime set_contains` constraint; only `katacontainer` remains isolated-kernel.
- [x] T003 `internal/sandbox/spec/schema_test.go`, `demand_test.go`: remove the gVisor nesting and
      dedupe cases, narrow the isolated-kernel table to `katacontainer`, and update the two
      `container_nesting` error strings, and add `TestSandboxRuntimeEnumRejectsGVisor` which pins
      that all six surviving runtimes decode while `gvisor` is rejected with the enum error.

## Phase 2 — Backend resolution & workarounds (FR-4, FR-5)

- [x] T004 `internal/sandbox/runtime/backend.go`: delete `GVisorOCIRuntime` and the gVisor
      `ContainerBackend` case; delete the now-unused `ExtraRunFlags` (`--log-driver=none`) and
      `RequiresDetachedExec` fields; keep `katacontainer` on `nerdctl` +
      `io.containerd.kata.v2` with `IsolatedKernel: true`.
- [x] T005 `internal/sandbox/runtime/spec.go`: `pluginPortPublishFlag()` no longer special-cases
      Windows gVisor and always returns `127.0.0.1::19500`; stop appending `ExtraRunFlags`.
- [x] T006 `internal/sandbox/runtime/podman.go`: delete the detached start/`exec`/`rm` gatekeeper
      branch so every gatekeeper runs the foreground `run --rm` form; update the engine/port-lock
      comments.
- [x] T007 `internal/sandbox/runtime/sidecar.go`: drop the `isGVisor` parameters and gVisor
      `--tmpfs /var/lib/docker:exec` branch; `katacontainer` always uses the loop-ext4 backing
      volume when a store volume is leased; error message now reads
      `requires runtime katacontainer (got %q)`.
- [x] T008 `internal/worker/daemon/daemon.go`: delete `runDetached` and the
      `RequiresDetachedExec` dispatch branch.
- [x] T009 `internal/harness/runtime/container_runner.go`: delete the keeper two-phase mode
      (`execArgs`, `detachedBeforeExec`, `buildDetachedExecArgs`, `removeDetachedKeeper`) so
      `Start` runs a single foreground `run`.
- [x] T010 `internal/sandbox/runtime/backend_test.go`, `podman_test.go`,
      `multi_runtime_integration_test.go`, `internal/worker/daemon/daemon_test.go`: drop the gVisor
      backend row, the detached-exec gatekeeper tests, the Sentry/grandchild gVisor branches, and
      the Windows bare `-p 19500` expectations.

## Phase 3 — Probing, routing & fixtures (FR-6, FR-8)

- [x] T011 `internal/sysinfo/nested_virt.go`: remove `ContainerVMProbe.HasGVisorShim`, the
      `containerd-shim-runsc-v1`/`runsc` probes, the `rdctl` `gvisor=` capability line and its parse
      case.
- [x] T012 `internal/sysinfo/probe.go`: `detectRuntimes` no longer advertises `gvisor`; only
      `katacontainer` stays gated behind `nerdctl` + KVM + kata shim.
- [x] T013 `internal/sysinfo/cdi.go`: `HasContainerRuntime` accepts only `docker`, `katacontainer`,
      `nerdctl`, `podman`.
- [x] T014 `internal/sysinfo/nested_virt_test.go`: remove the gVisor shim/PATH/`rdctl` cases and
      update the expected advertised runtime list to `katacontainer,nerdctl`.
- [x] T015 `internal/worker/runner/host_launcher.go` + `types.go`: drop the `gvisor` container
      runtime routing entry and refresh comments; `host_launcher_test.go` and
      `prompt_contract_test.go` tables updated.
- [x] T016 `internal/uidemo/workers.go`: demo runtime attribute becomes
      `docker,katacontainer,nerdctl,podman`.
- [x] T017 `internal/cli/workers_cmd_test.go` and `internal/harness/runtime/bridge_test.go`: fixtures
      and assertions use `docker` / `katacontainer` in place of `gvisor`.
- [x] T018 `web/src/views/WorkersView.spec.ts`: runtime pills, dropdown options and keyword-filter
      assertions no longer expect `gvisor`.

## Phase 4 — Contracts, tasks & verification (FR-7, FR-8)

- [x] T019 `docs/hcl-contract.md`: runtime enum, `container_nesting` compatibility matrix and error
      text, isolated-kernel macro table, sidecar storage/`dockerd` rows and the prompt contract now
      list only `host`, `podman`, `docker`, `nerdctl`, `katacontainer`.
- [x] T020 `docs/architecture-contract.md`: re-checked — it contains no gVisor reference, no change
      needed. `docs/stage9/` blueprints and completed `specs/13x-*` records stay untouched as frozen
      design history.
- [x] T021 `grep -rn "gvisor\|runsc" internal cmd pkg web docs/hcl-contract.md
      docs/architecture-contract.md` returns no matches outside frozen history.
- [x] T022 `go build ./...`, `go vet ./...` and the targeted suites
      (`internal/sandbox/...`, `internal/sysinfo/...`, `internal/worker/...`, `internal/cli/...`,
      `internal/harness/...`, `internal/uidemo/...`) pass.
- [x] T023 `go run ./scripts/check-go-quality.go` passes (exit 0, confirmed across three
      consecutive full runs). The gate initially exposed a test-isolation bug unrelated to this
      slice: `internal/git/gitignore_test.go` runs every case with `t.Parallel()` while mutating the
      process-global host gitignore-trust digest registry, so one test's reset revoked another
      test's just-recorded digest. Added a package-level `hostGitignoreTrustTestMu` mutex held via
      `lockHostGitignoreTrust(t)` for the whole body of every trust-touching test; the package now
      passes 10/10 consecutive `-race` runs.
- [x] T024 `web/`: `npm run typecheck`, `npx vitest run` (556 tests, 30 files) and `npm run build`
      pass.
