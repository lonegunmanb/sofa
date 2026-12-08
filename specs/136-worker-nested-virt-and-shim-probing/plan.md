# Plan: Slice 136 — Worker Startup Nested-Virt and Shim Probing

**Feature**: `specs/136-worker-nested-virt-and-shim-probing/`
**Blueprint**: `docs/stage9/136-worker-nested-virt-and-shim-probing.md`

## 1. Scope and file plan

| Action | Path | Purpose |
| :---: | :--- | :--- |
| Create | `internal/sysinfo/nested_virt.go` | `NestedVirtMode`, `ParseNestedVirtMode`, `ContainerVMProbe`, `VirtReader`, pure Linux probe, `rdctl shell` fallback |
| Create | `internal/sysinfo/nested_virt_test.go` | Platform-independent Tier 1 matrices |
| Modify | `internal/sysinfo/probe.go` | `ProbeOptions.NestedVirtMode`, `cpu.nested_virt` attribute, probe-aware `detectRuntimes` |
| Modify | `internal/sysinfo/cdi.go` | `HasContainerRuntime` accepts `katacontainer`/`gvisor` |
| Modify | `internal/cli/worker_cmd.go` | `EnvWorkerNestedVirt`, `ResolveWorkerNestedVirt`, `--nested-virt`, `hostCapacityFlags.NestedVirtMode` |
| Modify | `internal/cli/server_cmd.go` | `--nested-virt` flag, resolved only inside the `if dev` block |
| Modify | `internal/cli/worker_cmd_test.go` | Precedence, usage-error, and attribute-passthrough tests |

Out of scope (later slices): `137` engine dispatch, `138` harness bridge, `139` PKI, `141`/`142`
API/UI. No changes to `internal/sandbox/runtime`, `internal/actor`, or `wontonsched`.

## 2. Design decisions

### 2.1 Why a companion interface, not `HostReader` growth

`ip.go` already proved the pattern: `IPReader` is an *optional* companion interface. Adding a sixth
method to `HostReader` would break every `fakeReader` in `internal/sysinfo` and `cliFakeReader` in
`internal/cli` (dozens of compile sites) for no benefit. `VirtReader` keeps injected fakes
deterministic and untouched: a reader that does not implement it produces the zero probe, so
nothing is detected and `cpu.nested_virt` falls back to the mode/auto result.

### 2.2 Fail-closed virtualization detection

`HasKVM` requires `Mode()&os.ModeDevice != 0 && Mode()&os.ModeCharDevice != 0`. A plain file named
`/dev/kvm` or a missing device therefore forces `HasKVM = false` **and** `NestedVirt = false`
regardless of `sysfs`, because `NestedVirt` is only evaluated when `HasKVM` is true. This prevents a
worker from advertising L2 KVM capability it cannot actually provide.

### 2.3 Two virtualization sources

- **Linux (native, zero subprocess)**: `sysfs` `parameters/nested` (`1`/`Y`/`y`) is authoritative.
  On ARM64 the kernel exposes no such node, so the Apple Silicon / ARM64 path scans
  `/proc/cpuinfo` `Features:` with exact token matching (`nv`, `nv2`) so `nvproxy`-style substrings
  never produce a false positive.
- **Windows/macOS (Rancher Desktop)**: the container engine lives in a Linux VM, so probing runs
  `rdctl shell` with a frozen POSIX script covering the same semantics plus the `/opt/kata/bin`
  fallback. `cmd.WaitDelay` bounds a wedged shell, and only `stdout` is parsed so `wsl.exe` proxy
  warnings on `stderr` cannot corrupt the result.

### 2.4 Runtime discovery gating

`gvisor`/`katacontainer` are appended **only when `nerdctl` is on `PATH` and the probe is
available**, because slice 137 drives both through `nerdctl`. Kata additionally requires `HasKVM`
(the shim needs a hypervisor). The existing `runtimeCandidates` loop and final `sort.Strings` keep
the attribute sorted, and duplicates cannot occur because the probe candidates are disjoint from
the fixed candidate list.

### 2.5 Override semantics

`NestedVirtMode` is applied in `Probe`, not in the reader, so an operator override works even when
hardware probing fails or is unavailable: `NestedVirtTrue` → `"true"`, `NestedVirtFalse` →
`"false"`, otherwise auto.

### 2.6 CLI precedence and dev-only wiring

`ResolveWorkerNestedVirt` mirrors `ResolveWorkerAdvertiseIP` exactly: explicit flag > environment >
`auto`, with an invalid value reported as a usage error before any Dapr or state-dir work.
`sofa server` must remain a pure control plane by default, so `ResolveWorkerNestedVirt` is called
inside the `if dev` block only, alongside the other worker-capacity resolution.

## 3. TDD execution order

1. **Red**: `internal/sysinfo/nested_virt_test.go` (mode parsing, Intel/AMD/ARM64 matrix, Kata path
   fallback, fail-closed `/dev/kvm`, `rdctl` output parsing, probe integration) and the
   `internal/cli/worker_cmd_test.go` additions. Run `go test ./internal/sysinfo/ ./internal/cli/`
   and record the `undefined:` build failure.
2. **Green**: add `nested_virt.go`, then thread the probe through `probe.go`, `cdi.go`,
   `worker_cmd.go`, `server_cmd.go`.
3. **Refactor**: `gofmt -s`, `go vet ./...`, full `go test ./... -count=1`, then
   `go run ./scripts/check-go-quality.go`.

## 4. Risk register

| Risk | Mitigation |
| :--- | :--- |
| Registering `--nested-virt` on `server` leaks worker probing into control-plane mode | Resolution lives strictly inside `if dev`; a control-plane test asserts the invalid value is ignored |
| `rdctl shell` hangs on a broken WSL proxy | 3s context deadline + 2s `WaitDelay`; failure becomes a warning |
| ARM64 false positive from `nvproxy` | Exact `strings.Fields` token match, mirrored in the shell script's awk |
| New attribute breaks existing CLI assertions | Verified: CLI tests assert individual keys, never a full attribute map |
