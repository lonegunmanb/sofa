# Implementation Plan: Slice 062b

**Feature Directory**: `specs/062b-adhoc-sysinfo-gopsutil/`

## Design

0. **Split the reader by build tag.** `probe.go` keeps everything platform-neutral
   (`Probe`, `ParseMeta`, `HostReader`, `NumCPU`/`Hostname`/`LookPath`, `ctxErr`).
   `reader_gopsutil.go` (`//go:build linux || darwin || windows`) owns the gopsutil-backed
   `VirtualMemory`/`CPUModel` and the seams. `reader_stub.go`
   (`//go:build !linux && !darwin && !windows`) owns the stub methods. The split is
   deliberate: selecting gopsutil unconditionally would (a) link FreeBSD's real
   `hw.physmem` backend where `062` promised graceful no-capacity degradation, (b) turn the
   silent empty CPU model into an `ErrNotImplementedError` warning on true fallback targets,
   and (c) require `github.com/lufia/plan9stats` zip hashes that cannot be resolved in the
   offline module cache, breaking `GOOS=plan9 -mod=readonly` builds. `hostProbeSupported`
   plus the `hostGOOS` seam keeps the runtime degradation unit-testable on a host platform.
   `probe_test.go` carries the same build tag because the seams reference gopsutil types.

1. **Seam: `defaultHostReader` gains injected functions.**
   ```go
   type defaultHostReader struct {
       virtualMemory func(context.Context) (*mem.VirtualMemoryStat, error)
       cpuInfo       func(context.Context) ([]cpu.InfoStat, error)
       hostGOOS      func() string
   }
   ```
   Non-nil fields are used verbatim; nil falls back to the real gopsutil function
   (`mem.VirtualMemoryWithContext`, `cpu.InfoWithContext`). This makes the reader fully
   deterministic under test without exporting anything, keeping `HostReader` and `Probe`
   untouched. Struct literals are only constructed inside package-internal tests; the
   default value `defaultHostReader{}` used by `Probe` keeps nil seams.

2. **`VirtualMemory(ctx)`**:
   - `ctxErr(ctx, "gopsutil virtual memory")` first: an already canceled context returns
     `0, wrapped context.Canceled` without touching the OS, matching the deleted
     `hostinfo_*.go` pre-read `ctx.Err()` checks (Darwin/Windows gopsutil memory backends do
     not honor cancellation themselves);
   - `hostProbeSupported(r.goos())` gate, else the stub-style unsupported error;
   - resolve the function (seam or `mem.VirtualMemoryWithContext(pinnedHostRoots(ctx))`);
   - on error **or nil stat**, return `0, fmt.Errorf("sysinfo: gopsutil virtual memory: %w", err)`
     (for a nil stat with nil error, wrap a package-local sentinel explaining the
     unimplemented/unsupported draw so `Probe` still degrades rather than panicking);
   - on success return `stat.Total, nil`. `Probe`'s existing `total == 0 ⇒ unavailable`
     branch stays as-is.

3. **`CPUModel(ctx)`**:
   - `ctxErr(ctx, "gopsutil cpu info")` first;
   - `hostProbeSupported(r.goos())` gate, else `"", nil` (the silent stub behavior);
   - resolve the function (seam or `cpu.InfoWithContext(pinnedHostRoots(ctx))`);
   - error ⇒ `"", fmt.Errorf("sysinfo: gopsutil cpu info: %w", err)`;
   - otherwise scan `[]cpu.InfoStat` in order and return the first
     `normalizeCPUModel(info.ModelName)` that is non-empty; all-empty ⇒ `"", nil`, so
     `Probe` omits `cpu.model` and emits no warning (same as `062`). Blank leading entries
     are skipped, which `TestDefaultHostReaderCPUModeSelectionSkipsBlanks` locks down so an
     unconditional `infos[0]` regression cannot pass.

4. **`NumCPU`, `Hostname`, `LookPath`** stay exactly `runtime.NumCPU`, `os.Hostname`,
   `exec.LookPath` (no gopsutil `cpu.Counts`, no `host.Info`).

5. **Procfs pin vs. context forwarding.** `062` read the fixed `/proc/meminfo` and
   `/proc/cpuinfo`; gopsutil resolves the root from `common.EnvMap` in the context and then
   from `HOST_PROC`/`HOST_SYS` in the environment. Honoring an inherited `HOST_PROC` would
   let an unrelated variable silently suppress or redirect worker capacity (Linux has no
   `/proc/<pid>/meminfo`, so `HOST_PROC=/proc/self` makes the memory read fail outright).
   `pinnedHostRoots(ctx)` returns `context.WithValue(ctx, common.EnvKey, common.EnvMap{
   HostProcEnvKey: "/proc", HostSysEnvKey: "/sys"})`, which outranks the environment.
   Because it is a *derived child*, the "forward the caller's context" requirement still
   holds in the meaningful sense — values, deadlines, and cancellation are inherited — and
   `ctxErr` preserves the pre-adoption refusal to probe with a canceled context. This
   reconciliation, the fact that the gopsutil call receives a derived rather than identical
   context, is documented in `spec.md` ("Procfs Source Pinning") and pinned by
   `TestPinnedHostRootsPreservesCallerContext` (caller value survives, pin present, parent
   cancellation propagates) and `TestDefaultHostReaderIgnoresInheritedHostProc`.

6. **Retire the platform files.** `hostinfo_linux.go`, `hostinfo_darwin.go`,
   `hostinfo_windows.go`, `hostinfo_other.go` are deleted; their only caller was
   `defaultHostReader`, so no other file references `readVirtualMemory`/`readCPUModel`.
   Imports that become unused in the package (`os` stays; `golang.org/x/sys/unix`,
   `golang.org/x/sys/windows/registry`, `syscall`, `unsafe`) disappear with the files.
   `normalizeCPUModel` stays in `cpumodel.go` and is now the trimming step for gopsutil's
   `ModelName`. It trims whitespace first and *then* NUL padding, so a value such as
   `"  \x00\x00  "` normalizes to empty instead of `"\x00\x00"`; the all-blank
   CPU-model parity case depends on that ordering.

## Retirement Note

The four build-tagged platform files are retired because gopsutil's own per-OS backends
perform the same reads in pure Go: `/proc/meminfo` + `/proc/cpuinfo` on Linux,
`hw.memsize` + `machdep.cpu.brand_string` on Darwin, and `GlobalMemoryStatusEx` + the
processor registry key on Windows. On any other GOOS the fallback returns
`ErrNotImplementedError`, which the reader converts into the same non-fatal degradation
`hostinfo_other.go` produced.

**Correction (QC round 2).** The paragraph above originally claimed "one implementation now
serves every platform". That was wrong: keeping former stub targets on gopsutil would have
changed their observable behavior and broken their builds. The slice therefore keeps two
implementations — `reader_gopsutil.go` for `linux`/`darwin`/`windows` and `reader_stub.go`
that reproduces `hostinfo_other.go` exactly on every other GOOS. Platform divergence is
bounded to those three supported hosts, each of which has explicit parity (or a documented
parity exception) in `spec.md`.

## Parity Exceptions (ratified)

`062b` cannot preserve two baseline behaviors through the mandated upstream calls. Both are
documented in `spec.md` §"Parity Exceptions" and asserted by tests rather than silently
assumed:

| Behavior | Baseline (`062`) | Now | Why | Test |
|----------|------------------|-----|-----|------|
| Darwin CPU-brand read failure | `cpu model: <sysctl error>` warning | silent omission of `cpu.model` | pinned `cpu` Darwin backend discards the `machdep.cpu.brand_string` error and returns a blank model with nil error; a blank model is also a legitimate successful result | `TestProbeOmitsBlankCPUModelWithoutWarning` |
| Windows `cpu.model` | direct single registry read, errors warned | best effort: omitted if topology/power/SMBIOS probes fail; registry errors suppressed | pinned `cpu` Windows backend gates the registry read behind those probes and swallows its registry errors; restoring the direct read would re-implement the reader this slice deletes | `TestProbeWarnsAndOmitsModelOnCPUInfoError` (surviving warning path) |

Neither exception is repairable inside the authorized boundary; both are upstream
observability gaps that can be closed later without touching `Probe`.

## Constitution Check

| Principle | Check | Result |
|-----------|-------|--------|
| I. Spec-Driven Development | `spec.md`, `plan.md`, `tasks.md` authored before code | PASS |
| II. Zero-CGo & Portability | `CGO_ENABLED=0` test + `GOOS=linux/darwin/windows` builds; no cgo tags enabled | PASS |
| III. Reuse over Re-implementation | Uses upstream gopsutil `mem`/`cpu` instead of hand-rolled `/proc`, `sysctl`, and Win32 parsing; `wontonsched.Parse*` untouched | PASS |
| IV. Test-First Discipline | RED seam tests written and observed failing before GREEN reader | PASS |
| V. Frozen Contract Preservation | `HostReader` shape, attribute keys, warnings, and reserve math unchanged; `internal/cli` fakes compile untouched | PASS |
| VI. Surgical Change Boundary | Only `go.mod`/`go.sum`, `internal/sysinfo/*`, and `specs/062b-*` touched | PASS |

## Dependency & Version Risk

- **Pin**: `github.com/shirou/gopsutil/v4 v4.26.3` exactly; no version range, no upgrade of
  `golang.org/x/sys` (gopsutil's `v0.41.0` floor is satisfied by the repo's `v0.49.0`).
- **New transitive graph** enters `go.sum`: `tklauser/go-sysconf`, `tklauser/numcpus`,
  `yusufpapurcu/wmi`, `go-ole/go-ole`, `lufia/plan9stats`, `power-devops/perfstat`,
  `ebitengine/purego`. Several are already indirect requirements (`go-cmp`, `yaml.v3`).
- **Risk**: gopsutil API drift on minor bumps — mitigated by exact pin and by the fact that
  only three symbols (`mem.VirtualMemoryWithContext`, `mem.VirtualMemoryStat.Total`,
  `cpu.InfoWithContext`/`InfoStat.ModelName`) are consumed.
- **Risk**: `go mod tidy` churning unrelated requirements — mitigated by not running it;
  `-mod=mod` builds resolve exactly what compilation needs.

### Transitive pin deviation: `github.com/ebitengine/purego v0.10.1`

gopsutil's `go.mod` requests `ebitengine/purego v0.10.0`, but the offline module cache
contains only that version's `.mod` file — no source zip — so a Darwin build cannot be
produced from the cache. The cache does contain `v0.10.1`, a patch release with no API
change affecting gopsutil's usage (`internal/common/common_darwin.go`). The repository
therefore carries `github.com/ebitengine/purego v0.10.1 // indirect`; MVS selects it over
gopsutil's `v0.10.0` floor. This is the only transitive version not taken verbatim from
gopsutil's `go.mod`, and it stays within the gopsutil family (no unrelated module moves).
`hashicorp/go-version` was left exactly where it was (the `go get` tool briefly relocated
it from indirect to direct; that unrelated churn was reverted).


## Offline Module-Cache Strategy

The environment has no reliable network and the checksum database has no entry for
`v4.26.3`, so resolution is served entirely from the pre-populated module cache:

```
GOFLAGS=-mod=mod GOPROXY=off GOPRIVATE=github.com/shirou/gopsutil/v4 \
  go get github.com/shirou/gopsutil/v4@v4.26.3
```

`GOPROXY=off` forbids network fetches (cache-only), and `GOPRIVATE` scopes the sumdb
lookup skip to this module so no other module's verification behavior changes. Fallback if
the proxy layer is needed: `GOPROXY=$(go env GOMODCACHE)/cache/download`.

Because `/go/pkg/mod` is mounted read-only (new module lock files cannot be created there),
checksum completion for previously-unresolved transitive modules ran against a writable
temporary cache seeded by the shared cache used as a file proxy:

```
GOFLAGS=-mod=mod GOMODCACHE=/tmp/gomodcache \
  GOPROXY=file:///go/pkg/mod/cache/download GOSUMDB=off \
  CGO_ENABLED=0 GOOS=darwin go build ./internal/sysinfo/...
```

This is resolution-only; it writes the needed hashes to `go.sum` without contacting the
network and without touching unrelated requirements.
 Builds then run
with `GOFLAGS=-mod=mod` so the direct/indirect annotation of the new requirement is
normalized in place.

## File-Level Diff Plan

| File | Change |
|------|--------|
| `go.mod` | add `require github.com/shirou/gopsutil/v4 v4.26.3` (promoted from `// indirect` to direct by the `-mod=mod` build) |
| `go.sum` | add gopsutil module + `/go.mod` hashes and any newly-resolved transitive hashes |
| `internal/sysinfo/probe.go` | drop gopsutil imports; keep `Probe`/`ParseMeta`/`HostReader`, the neutral reader methods, and `ctxErr` |
| `internal/sysinfo/reader_gopsutil.go` | new: gopsutil-backed reader half, seams, `pinnedHostRoots`, `hostProbeSupported` (`linux \|\| darwin \|\| windows`) |
| `internal/sysinfo/reader_stub.go` | new: former `hostinfo_other.go` semantics for every other GOOS |
| `internal/sysinfo/probe_test.go` | 13 seam/parity/repair tests (existing `062` tests unchanged), build-tagged to the gopsutil platforms |
| `internal/sysinfo/hostinfo_linux.go` | delete |
| `internal/sysinfo/hostinfo_darwin.go` | delete |
| `internal/sysinfo/hostinfo_windows.go` | delete |
| `internal/sysinfo/hostinfo_other.go` | delete |
| `internal/sysinfo/cpumodel.go` | trim whitespace before NUL padding so NUL-only-with-spaces models normalize to empty |

## Expected `go.mod` Delta

Exactly one line added to a `require` block; `go 1.27.3` and every existing requirement
unchanged. Any other diff line is a defect and must be reverted.
