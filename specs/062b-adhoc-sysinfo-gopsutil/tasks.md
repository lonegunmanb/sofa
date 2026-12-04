# Tasks: Slice 062b (TDD ordered)

Tests are never optional. Each story lists RED test tasks before GREEN implementation.
A task is marked `[x]` only after its gate passes.

## Story 1 — Dependency pin (verify, no behavior change)

- [x] T1.1 Resolve `github.com/shirou/gopsutil/v4@v4.26.3` from the local module cache
      (`GOFLAGS=-mod=mod GOPROXY=off GOPRIVATE=…`), with the proxy-cache fallback ready.
- [x] T1.2 Gate: read-only `git diff go.mod go.sum` shows only gopsutil-related lines
      (one `require`, gopsutil hashes, transitive hashes) and no `go` directive change.
- [x] T1.3 Gate: `go build ./internal/sysinfo/...` leaves the pre-existing `062` tests green
      (no behavior change from the dependency alone).

## Story 2 — RED: deterministic gopsutil-backed reader tests

- [x] T2.1 RED: `TestDefaultHostReaderUsesGopsutilVirtualMemory` (seam returns
      `Total: 68719476736` ⇒ `VirtualMemory` returns it with nil error).
- [x] T2.2 RED: `TestDefaultHostReaderUsesGopsutilCPUModel` (trimmed first model;
      empty slice ⇒ `""`, nil; seam error ⇒ non-nil error citing the cause).
- [x] T2.3 RED: `TestDefaultHostReaderPropagatesReaderErrors` (memory seam error is
      `errors.Is`-visible and total is 0; nil stat pointer ⇒ error, no panic).
- [x] T2.4 RED: `TestDefaultHostReaderContextForwarded` (value key on `ctx` observed by seam).
- [x] T2.5 RED: `TestProbeWithDefaultReaderOnRealHost` (linux/darwin/windows only:
      `Probe` with no reader ⇒ >0 bytes, no error, `cpu.cores` non-empty,
      `memory.total` round-trips).
- [x] T2.6 Gate: `go test ./internal/sysinfo/ -run 'TestDefaultHostReader|TestProbeWithDefaultReader'`
      fails for the expected reason (seam fields do not exist / reader not gopsutil-backed)
      before implementation.

## Story 3 — GREEN: single gopsutil host reader

- [x] T3.1 GREEN: `defaultHostReader{virtualMemory, cpuInfo}` seam fields; `VirtualMemory`
      wraps gopsutil errors, guards nil stats, returns `stat.Total`.
- [x] T3.2 GREEN: `CPUModel` wraps errors and returns the first non-empty
      `normalizeCPUModel(ModelName)`; all-empty ⇒ `"", nil`.
- [x] T3.3 GREEN: `NumCPU`/`Hostname`/`LookPath` unchanged (`runtime`, `os`, `exec`).
- [x] T3.4 GREEN: delete `hostinfo_linux.go`, `hostinfo_darwin.go`, `hostinfo_windows.go`,
      `hostinfo_other.go`; confirm no unused imports remain.
- [x] T3.5 Gate: Story 2 tests pass; all pre-existing `062` tests pass unmodified.

## Story 4 — REFACTOR & parity audit

- [x] T4.1 `go test ./internal/cli/ -count=1` passes with its `HostReader` fakes
      unchanged (frozen-interface proof).
- [x] T4.2 Confirm `Probe` warning strings (`hostname: %v`, `cpu model: %v`), attribute
      keys, zero-total degradation, and reserve math are unchanged (grep + green tests).
- [x] T4.3 Document platform-file retirement in `plan.md` (gopsutil per-OS backends;
      graceful error on unsupported GOOS).
- [x] T4.4 Gate: `gofmt -l .` clean.
- [x] T4.5 Gate: `go vet ./...` clean.
- [x] T4.6 Gate: `go test ./internal/sysinfo/... -count=1` green.
- [x] T4.7 Gate: `CGO_ENABLED=0 go test ./internal/sysinfo/... -count=1` green.
- [x] T4.8 Gate: `CGO_ENABLED=0 GOOS=linux go build ./internal/sysinfo/...` green.
- [x] T4.9 Gate: `CGO_ENABLED=0 GOOS=darwin go build ./internal/sysinfo/...` green.
- [x] T4.10 Gate: `CGO_ENABLED=0 GOOS=windows go build ./internal/sysinfo/...` green.
- [x] T4.11 Gate: `CGO_ENABLED=0 go build ./...` green.
- [x] T4.12 Gate: `go test ./... -count=1` green (full repo, incl. `internal/cli`).
- [x] T4.13 Gate: `go test ./internal/sysinfo/... -count=1 -race` green.

## Story 5 — QC repair round (blockers QC-001 … QC-006, suggestion QC-008)

Every repair task below was written as a failing test first; the RED run that produced
`TestDefaultHostReaderRejectsCanceledContext`, `TestProbeWithDefaultReaderCanceledContext`,
`TestDefaultHostReaderUnsupportedGOOS`, `TestDefaultHostReaderIgnoresInheritedHostProc`, and
`TestDefaultHostReaderCPUModeSelectionSkipsBlanks` failures (plus the Plan 9 build failure)
was observed before the corresponding implementation. The remaining QC items are
documentation/ratification tasks whose "gate" is a green suite plus a spec review.

### QC-001 — Linux procfs source parity
- [x] T5.1 RED: `TestDefaultHostReaderIgnoresInheritedHostProc` sets `HOST_PROC=/proc/self` and
  asserts the default reader still reports a positive total and `Probe` still emits
  `memory.total`/`cpu.cores`; fails without pinning.
- [x] T5.2 GREEN: `pinnedHostRoots(ctx)` injects `common.EnvMap{HostProcEnvKey: "/proc",
  HostSysEnvKey: "/sys"}` through `common.EnvKey` (context outranks the environment).
- [x] T5.3 `TestPinnedHostRootsPreservesCallerContext` pins the QC-002 coexistence contract:
  caller value survives, both roots are pinned, parent cancellation propagates.

### QC-002 — canceled-context parity
- [x] T5.4 RED: `TestDefaultHostReaderRejectsCanceledContext` (both reader methods return a
  `context.Canceled`-wrapping error and never call the seam) and
  `TestProbeWithDefaultReaderCanceledContext` (degraded result: memory error, `cpu.model`
  warning, both attributes omitted).
- [x] T5.5 GREEN: `ctxErr(ctx, op)` pre-check at the top of `VirtualMemory`/`CPUModel`.
- [x] T5.6 Live contexts are still forwarded: `TestDefaultHostReaderContextForwarded` remains
  green for the seam path.

### QC-003 — other-GOOS fallback parity
- [x] T5.7 RED: `TestDefaultHostReaderUnsupportedGOOS` (freebsd, plan9, netbsd, openbsd,
  solaris, aix) asserts the old stub semantics: `sysinfo: memory probing unsupported on
  <goos>` and an empty CPU model with **nil** error.
- [x] T5.8 GREEN: `reader_gopsutil.go` (`linux || darwin || windows`) vs `reader_stub.go`
  (`!linux && !darwin && !windows`) build-tag split, so former stub targets never link a
  gopsutil backend; `hostProbeSupported` + the `hostGOOS` seam keep the runtime path testable.
- [x] T5.9 Gate: `CGO_ENABLED=0 GOOS=plan9 go build -mod=readonly ./internal/sysinfo/...` and
  `... GOOS=freebsd ...` are green (previously blocked on an unresolvable
  `github.com/lufia/plan9stats` zip).
- [x] T5.10 Noted deviation: `CGO_ENABLED=0 GOOS=plan9 go build ./...` fails inside the
  unrelated `github.com/armon/go-metrics` dependency (`syscall.Signal` undefined on Plan 9),
  pre-existing and outside this slice's boundary; the slice's `./internal/sysinfo/...`
  scope builds clean.

### QC-004 — Darwin CPU-model warning
- [x] T5.11 Ratified as an explicit parity exception in `spec.md` §"Parity Exceptions" and
  `plan.md`: a failed `machdep.cpu.brand_string` sysctl is indistinguishable from an empty
  model at the gopsutil boundary, so it degrades silently.
- [x] T5.12 Coverage: `TestProbeOmitsBlankCPUModelWithoutWarning` and
  `TestDefaultHostReaderCPUModeSelectionSkipsBlanks` prove a successfully returned blank
  model yields `("", nil)`, no `cpu.model`, and no `cpu model` warning.

### QC-005 — CPU-model selection coverage
- [x] T5.13 RED: success fixture now leads with `"   "`, `"\x00"`, and `"  \x00\x00  "`
  before the valid `"AMD EPYC 7B12  \x00"`, plus an all-blank non-empty slice case.
- [x] T5.14 GREEN: first-non-empty selection loop in `reader_gopsutil.go`.
- [x] T5.15 Fix exposed by T5.13: `normalizeCPUModel` now trims whitespace before NUL padding,
  so `"  \x00\x00  "` normalizes to empty instead of `"\x00\x00"`.

### QC-006 — Windows CPU-model parity
- [x] T5.16 Ratified as an explicit parity exception in `spec.md` and `plan.md`: `cpu.model`
  is best effort because the pinned backend gates the registry read behind
  topology/power/SMBIOS probes and suppresses registry errors.
- [x] T5.17 Coverage: `TestProbeWarnsAndOmitsModelOnCPUInfoError` drives a backend error and
  asserts the surviving `cpu model: ...` warning plus omission of `cpu.model`.

### QC-008 — summary honesty
- [x] T5.18 `/.sofa/artifacts/summary.md` distinguishes host-verified behavior (linux/amd64)
  from cross-compile-only targets and enumerates every behavior change.

### Repair-round gates
- [x] T5.19 Gate: `gofmt -l .` clean.
- [x] T5.20 Gate: `go vet ./...` clean.
- [x] T5.21 Gate: `go test ./internal/sysinfo/... -count=1` green (CGO on and off).
- [x] T5.22 Gate: `CGO_ENABLED=0 GOOS=linux|darwin|windows|plan9|freebsd go build
  -mod=readonly ./internal/sysinfo/...` green.
- [x] T5.23 Gate: `CGO_ENABLED=0 go build ./...` and `go test ./... -count=1` green.
- [x] T5.24 Gate: `go test ./internal/sysinfo/... -count=1 -race` green.

## Verification Evidence (2026-12-04)

- `go.mod`/`go.sum` reviewed with read-only `git diff` against base `4f32f21`: the only
  `go.mod` lines are `github.com/shirou/gopsutil/v4 v4.26.3` (direct) plus its transitive
  `ebitengine/purego`, `go-ole/go-ole`, `tklauser/go-sysconf`, `tklauser/numcpus`,
  `yusufpapurcu/wmi` (indirect). `go 1.27.3` unchanged; `hashicorp/go-version` stays
  indirect exactly as before.
- RED evidence: `go test ./internal/sysinfo/ -run 'TestDefaultHostReader|TestProbeWithDefaultReader'`
  failed with `unknown field virtualMemory in struct literal of type defaultHostReader`
  (and `cpuInfo`) before Story 3.
- GREEN: all five `TestDefaultHostReader*` tests and `TestProbeWithDefaultReaderOnRealHost`
  pass; the full pre-existing `062` suite passes unmodified.
- Gate results: `gofmt -l .` empty; `go vet ./...` clean;
  `go test ./internal/sysinfo/... -count=1` OK;
  `CGO_ENABLED=0 go test ./internal/sysinfo/... -count=1` OK;
  `CGO_ENABLED=0 GOOS=linux|darwin|windows go build ./internal/sysinfo/...` OK;
  `CGO_ENABLED=0 go build ./...` OK; `go test ./... -count=1` OK (incl. `internal/cli`);
  `go test ./internal/sysinfo/... -count=1 -race` OK.

## Repair-Round Verification Evidence

- RED (repair round): reverting the four repair behaviors produced
  `FAIL TestDefaultHostReaderIgnoresInheritedHostProc`,
  `FAIL TestDefaultHostReaderRejectsCanceledContext`,
  `FAIL TestDefaultHostReaderCPUModeSelectionSkipsBlanks/whitespace_and_NUL_leading_models_are_skipped`
  (`CPUModel = "\x00\x00"`), `FAIL TestDefaultHostReaderUnsupportedGOOS` on
  freebsd/openbsd/netbsd/aix/plan9/solaris, and
  `FAIL TestProbeWithDefaultReaderCanceledContext`.
- RED (build): `CGO_ENABLED=0 GOOS=plan9 go build -mod=readonly ./internal/sysinfo/...`
  failed with `missing go.sum entry for module providing package
  github.com/lufia/plan9stats`; the offline cache has only the `.mod` for that pseudo-version,
  so the fix was the build-tag split rather than adding an unresolvable zip.
- GREEN: 13 tests in `probe_test.go` pass, including
  `TestPinnedHostRootsPreservesCallerContext`, `TestDefaultHostReaderIgnoresInheritedHostProc`,
  `TestProbeOmitsBlankCPUModelWithoutWarning`, and
  `TestProbeWarnsAndOmitsModelOnCPUInfoError`.
- Gates: `gofmt -l .` empty; `go vet ./...` clean;
  `go test ./internal/sysinfo/... -count=1` ok (CGO on and off);
  `go test ./internal/sysinfo/... -count=1 -race` ok;
  `CGO_ENABLED=0 GOOS=linux|darwin|windows|plan9|freebsd go build -mod=readonly ./internal/sysinfo/...`
  ok; `CGO_ENABLED=0 go build ./...` ok; `go test ./... -count=1` ok.
- Out-of-scope pre-existing failure recorded for transparency:
  `CGO_ENABLED=0 GOOS=plan9 go build ./...` fails inside the unrelated
  `github.com/armon/go-metrics` dependency (`syscall.Signal` undefined on Plan 9).
