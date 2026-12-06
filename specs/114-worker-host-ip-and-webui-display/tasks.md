# Tasks: slice 114 — worker host IP detection & CLI/API/Web UI display

**Feature**: `specs/114-worker-host-ip-and-webui-display/`
**Blueprint**: `docs/stage7/114-worker-host-ip-and-webui-display.md`
**Status**: complete — all tasks done, all gates green.

Legend: `[x]` done. TDD order: every RED test task precedes its implementation task.

Scope is limited to the files named by the blueprint plus this spec directory. No git command
(`add`/`commit`/`push`/`checkout`/`reset`/`clean`/`status`) was run by the agent; the host captures
the workspace.

## Phase 1 — Spec-first artifacts

- [x] T001 Author `spec.md` (problem statement, US1–US4, in/out-of-scope files, FR-001..FR-012, success criteria, zero-secret invariant).
- [x] T002 Author `plan.md` (Constitution Check, exact files, helper signatures, data flow, frontend structure, D1–D6 decisions).
- [x] T003 Author `research.md` (R1–R7: UDP dial semantics, virtual-NIC filtering, composition over interface extension, precedence, failure matrix, allow-list threat model, clipboard UX).
- [x] T004 Author `data-model.md` (`attributes["ip"]`, `ProbeOptions.AdvertiseIP`, `IPReader`, precedence matrix, warning shape, CLI/UI display model, failure matrix).
- [x] T005 Author `contracts/worker-host-ip.md` (C1 probe, C2 CLI, C3 API allow-list, C4 CLI table, C5 UI test ids, C6 non-goals).
- [x] T006 Author `quickstart.md` (targeted RED/GREEN commands, full gate sequence, manual checks).
- [x] T007 Author `tasks.md` (this file).

## Phase 2 — RED: failing `internal/sysinfo` tests

- [x] T008 Add `internal/sysinfo/ip_test.go`: `TestNormalizeAdvertiseIP`, `TestIsVirtualInterfaceName`, `TestIPAddress_PrefersDefaultRoute`, `TestIPAddress_FallsBackToPhysicalInterfaceAndFiltersVirtual`, `TestIPAddress_PrefersIPv4OverIPv6`, `TestIPAddress_FallsBackToIPv6WhenNoIPv4`, `TestIPAddress_ErrorsWhenOnlyLoopbackOrVirtual`, `TestDefaultRouteIPv4UsesDialSeam`.
- [x] T009 Extend `internal/sysinfo/probe_test.go`: `TestProbe_AdvertiseIPOverridesAutoDetection`, `TestProbe_InvalidAdvertiseIPWarnsAndOmitsIP`, `TestProbe_UsesIPReaderWhenAdvertiseIPUnset`, `TestProbe_NoIPAttributeWithoutIPReader`, `TestProbe_BlankAdvertiseIPFallsBackToReader`.
- [x] T010 Run the focused RED gate and record the failure evidence below.

RED evidence — `go test ./internal/sysinfo/ -run '…' -count=1`:

```text
# github.com/lonegunmanb/sofa/internal/sysinfo [github.com/lonegunmanb/sofa/internal/sysinfo.test]
internal/sysinfo/ip_test.go:26:56: undefined: defaultRouteIPv4Fn
internal/sysinfo/ip_test.go:26:76: undefined: physicalInterfaceIPFn
internal/sysinfo/ip_test.go:26:99: undefined: hostInterfaces
internal/sysinfo/ip_test.go:26:115: undefined: interfaceAddrs
internal/sysinfo/ip_test.go:28:49: undefined: detectFirstPhysicalInterfaceIP
internal/sysinfo/ip_test.go:32:3: too many errors
FAIL	github.com/lonegunmanb/sofa/internal/sysinfo [build failed]
```

Same reason for the `Probe` tests: `ProbeOptions.AdvertiseIP`, `IPReader`, `NormalizeAdvertiseIP`
and `isVirtualInterfaceName` did not exist yet.

## Phase 3 — GREEN: `internal/sysinfo` implementation

- [x] T011 `internal/sysinfo/ip.go`: `IPReader`, `virtualInterfacePrefixes`, test seams (`defaultRouteIPv4Fn`, `physicalInterfaceIPFn`, `hostInterfaces`, `interfaceAddrs`, `defaultRouteDial`), `IPAddress`, `defaultRouteIPv4`, `detectFirstPhysicalInterfaceIP`, `isVirtualInterfaceName`, `isUsableIP`, `canonicalIP`, `NormalizeAdvertiseIP`.
- [x] T012 `internal/sysinfo/probe.go`: `ProbeOptions.AdvertiseIP` + the override/`IPReader` block after hostname.
- [x] T013 Re-run the focused `sysinfo` gate → GREEN.

```text
$ go test ./internal/sysinfo/ -count=1
ok  	github.com/lonegunmanb/sofa/internal/sysinfo	0.007s
```

## Phase 4 — RED: failing `internal/cli` and `internal/server` tests

- [x] T014 `internal/cli/worker_cmd_test.go`: `TestResolveWorkerAdvertiseIP`, `TestWorkerRejectsInvalidAdvertiseIP`, `TestWorkerRejectsInvalidAdvertiseIPEnv`, `TestWorkerAdvertiseIPFeedsRegistration`, `TestWorkerAdvertiseIPEnvFeedsRegistration`, `TestDevServerAdvertiseIPFeedsRegistration`, `TestControlPlaneServerIgnoresInvalidAdvertiseIP`, `TestWorkerAdvertiseIPFlagRegistered`.
- [x] T015 `internal/cli/workers_cmd_test.go`: fixture `ip` attribute, `TestWorkersListTable` header/row update, `TestWorkersListIPColumnMissingShowsDash`.
- [x] T016 `internal/server/workers_test.go`: `TestListWorkersSnapshot` gains `ip` in the fixture and asserts `ip` passes the allow-list while forbidden keys stay filtered.
- [x] T017 Run the focused RED gates and record the failure evidence below.

RED evidence — `go test ./internal/cli/ -run '…' -count=1`:

```text
internal/cli/worker_cmd_test.go:1451:73: undefined: EnvWorkerAdvertiseIP
internal/cli/worker_cmd_test.go:1468:16: undefined: ResolveWorkerAdvertiseIP
internal/cli/worker_cmd_test.go:1522:29: undefined: EnvWorkerAdvertiseIP
FAIL	github.com/lonegunmanb/sofa/internal/cli [build failed]
```

RED evidence — `go test ./internal/server/ -run TestListWorkersSnapshot -count=1`
(the fixture carries `ip` but the handler still filters it out):

```text
--- Expected
+++ Actual
@@ -1 +1 @@
-10.0.0.11
+
Test:        TestListWorkersSnapshot
FAIL	github.com/lonegunmanb/sofa/internal/server	0.012s
```

The `TestWorkersList*` assertions were red for the same reason at the CLI level: the table had no
`IP` column (header mismatch) once the fixture carried `ip`.

## Phase 5 — GREEN: CLI + server implementation

- [x] T018 `internal/cli/worker_cmd.go`: `EnvWorkerAdvertiseIP`, `ResolveWorkerAdvertiseIP`, `hostCapacityFlags.AdvertiseIP`, `--advertise-ip` registration, early resolve inside `RunE`, `ProbeOptions.AdvertiseIP` wiring.
- [x] T019 `internal/cli/server_cmd.go`: `--advertise-ip` registration + `--dev`-only resolve/pass-through.
- [x] T020 `internal/cli/workers_cmd.go`: `IP` header, `workerIP`, row wiring.
- [x] T021 `internal/server/workers_handlers.go`: allow-list gains the literal `ip`.
- [x] T022 Re-run the focused CLI/server gates → GREEN.

```text
$ go test ./internal/cli/ -run 'TestResolveWorkerAdvertiseIP|TestWorker.*AdvertiseIP|TestDevServer.*AdvertiseIP|TestControlPlaneServer.*AdvertiseIP|TestWorkersList' -count=1
ok  	github.com/lonegunmanb/sofa/internal/cli	0.020s
$ go test ./internal/server/ -run TestListWorkersSnapshot -count=1
ok  	github.com/lonegunmanb/sofa/internal/server	0.012s
```

## Phase 6 — RED: failing frontend tests

- [x] T023 `web/src/views/WorkersView.spec.ts`: fixture `ip` on `cpu-1`; host-meta rendering, separator omission, whole-row omission, IP-fragment search, 1500 ms `Copied` copy test.
- [x] T024 Run the focused RED gate and record the failure evidence below.

RED evidence — `npm --prefix web test -- --run src/views/WorkersView.spec.ts`:

```text
 ❯ DOMWrapper.get node_modules/@vue/test-utils/dist/vue-test-utils.cjs.js:5153:9
     ❯ src/views/WorkersView.spec.ts:627:43
 Test Files  1 failed (1)
      Tests  5 failed | 14 passed (19)
```

All five failures were `Unable to get [data-testid="worker-host-meta"]` / `[data-testid="worker-ip"]`
(and the copy-button variant): the card header had no host identity row yet.

## Phase 7 — GREEN: frontend implementation

- [x] T025 `web/src/views/WorkersView.vue`: `workerHostname`/`workerIP`, `copiedIPWorkerId`, `copyWorkerIP` with 1500 ms reset + unmount cleanup, IP in the search haystack, placeholder `hostname, ip, runtime, pool…`.
- [x] T026 `web/src/views/WorkersView.vue`: card header host-meta row (`worker-host-meta` / `worker-hostname` / `worker-ip`), conditional `·` separator, styles.
- [x] T027 Re-run the focused frontend gate → GREEN.

```text
$ npm --prefix web test -- --run src/views/WorkersView.spec.ts
 ✓ src/views/WorkersView.spec.ts (19 tests) 182ms
 Test Files  1 passed (1)
      Tests  19 passed (19)
```

## Phase 8 — Gates

- [x] T028 `gofmt -l .` (must print nothing).
- [x] T029 `go vet ./...` (clean).
- [x] T030 `go test ./... -count=1` (full Tier 1).
- [x] T031 `npm --prefix web run typecheck` (clean).
- [x] T032 `npm --prefix web test -- --run` (full Vitest suite).
- [x] T033 `go run ./scripts/build-webui.go` regenerated `internal/webui/dist/*` (no hand edits).
- [x] T034 Re-run `go test ./... -count=1` and `gofmt -l .` after dist regeneration.
- [x] T035 Write `/.sofa/artifacts/summary.md` and confirm the changed-file set is within the blueprint allow-list.

## QC rework — round 1 (five accepted blockers)

All five were confirmed genuine before editing; each fix is guarded by a test that was proven RED
by temporarily reverting the fix.

- [x] T036 QC-001 — `sofa server --dev` now resolves `--advertise-ip` / `SOFA_WORKER_ADVERTISE_IP` in a
      `dev`-gated block immediately after `lookupEnvFunc(opts)`, before stall-timeout, host-sandbox,
      scheduler and listener validation, so an invalid IP is the first usage error.
      Tests: `TestDevServerRejectsInvalidAdvertiseIP` and `TestDevServerRejectsInvalidAdvertiseIPEnv`
      drive the real `Run` entry point with a *non-loopback* internal listener and assert exit 2 with
      `advertise-ip` / `SOFA_WORKER_ADVERTISE_IP` and no `internal dapr callback` text;
      `TestDevServerAdvertiseIPEnvFeedsRegistration` proves the env-only dev pass-through.
- [x] T037 QC-002 — `Probe` now runs non-blank `IPReader` output through `NormalizeAdvertiseIP`, so
      `attributes["ip"]` is canonical and invalid reader output becomes a non-fatal `ip: ` warning
      with the key omitted.
      Tests: `TestProbe_UsesIPReaderWhenAdvertiseIPUnset/mapped_ipv4_is_canonicalized` (`::ffff:10.0.0.7`
      → `10.0.0.7`) and `.../invalid_reader_output_warns_and_omits_key`.
- [x] T038 QC-003 — `copyWorkerIP` re-checks the existing `disposed` flag immediately after
      `await navigator.clipboard.writeText(...)`, returning before any state write or `setTimeout`.
      Test: `ignores a clipboard write that settles after unmount` (deferred promise resolved after
      `wrapper.unmount()`, asserts `vi.getTimerCount() === 0`).
- [x] T039 QC-004 — `fakeUDPConn` records `writes` and `closes`; the route test asserts zero writes
      and exactly one close on both the accepted and the rejected-`LocalAddr` paths.
      `TestIPAddress_SkipsDownInterfaceWithoutLoopback` puts a usable address on a down non-loopback
      NIC to isolate the `FlagUp` filter, and `TestIsUsableIPRejectsRequiredFamilies` covers
      unspecified (`0.0.0.0`, `::`), loopback, link-local unicast (`169.254.10.1`, `fe80::1`),
      link-local multicast (`224.0.0.251`, `ff02::fb`) and malformed/nil input.
- [x] T040 QC-005 — `WorkersView.spec.ts` gained `does nothing when the clipboard API is unavailable`
      (no throw, label unchanged, only the poll interval timer) and
      `restarts the confirmation window when the IP is copied again` (second click at t=1000 ms keeps
      `Copied` past t=1500 ms and reverts only after the new 1500 ms window).

### Mutation evidence (each new test was RED before its fix)

```text
# QC-001: resolution moved back below listener validation
"error: server: internal dapr callback addr \"0.0.0.0:50051\" must be a loopback IP (127.0.0.1 or ::1)\n"
      does not contain "SOFA_WORKER_ADVERTISE_IP"
FAIL	github.com/lonegunmanb/sofa/internal/cli

# QC-002: reader branch reverted to plain TrimSpace
--- FAIL: TestProbe_UsesIPReaderWhenAdvertiseIPUnset/invalid_reader_output_warns_and_omits_key
        probe_test.go:1043: ip must be omitted for invalid reader output, got "not-an-ip"

# QC-003: disposed guard removed
× WorkersView.vue — worker host identity > ignores a clipboard write that settles after unmount
      Tests  1 failed | 21 passed (22)

# QC-004: FlagUp skip removed
--- FAIL: TestIPAddress_SkipsDownInterfaceWithoutLoopback
        ip_test.go:360: IPAddress = "10.9.9.9", want the up NIC address "10.0.3.7"
```

### Re-run gates after the QC fixes

```text
$ gofmt -l .                       # (empty)
$ go vet ./...                     # exit 0
$ go test ./... -count=1           # no FAIL lines
$ npm --prefix web run typecheck   # clean
$ npm --prefix web test -- --run
 Test Files  28 passed (28)
      Tests  512 passed (512)
$ go run ./scripts/build-webui.go
Synced /workspace/web/dist -> /workspace/internal/webui/dist
$ go test ./... -count=1           # after regeneration: no FAIL lines
$ gofmt -l .                       # after regeneration: (empty)
```

## QC rework — round 2 (three accepted blockers)

Each finding was re-checked against the source before editing; all three were genuine. Every fix is
guarded by a test proven RED by temporarily reverting the fix (backups taken to `/tmp`, restored
before the next run).

- [x] T041 QC-004 (reopened) — the route/interface contract is now independently load-bearing:
      `fakeUDPConn` counts `writes` and `closes` (a UDP "connect" must never transmit, and the
      connection must always be closed), asserted on the accepted-route path *and* on the
      rejected-`LocalAddr` path; `TestIPAddress_SkipsDownInterfaceWithoutLoopback` isolates the
      `FlagUp` filter with a down non-loopback NIC; **new**
      `TestIPAddress_SkipsUpLoopbackFlaggedInterface` isolates the `FlagLoopback` filter with a
      loopback-flagged NIC named `eth7` that is up and carries `172.20.0.1/16`, competing with the
      usable `eth0` `10.0.4.8`; `TestIsUsableIPRejectsRequiredFamilies` covers unspecified
      (`0.0.0.0`, `::`), loopback, link-local unicast (`169.254.10.1`, `fe80::1`), link-local
      multicast (`224.0.0.251`, `ff02::fb`), nil and malformed `net.IP{1,2,3}`.
- [x] T042 QC-006 — `copyWorkerIP` now cancels the previous reset **before** starting the write
      (immediately after the capability guard, before `await writeText`) and resets
      `copyResetTimer` to `undefined`, so a copy whose write is still pending — or later rejects —
      cannot leave the earlier reset armed. The post-await `disposed` guard is unchanged and the new
      1500 ms timer is still scheduled only on success.
      Tests: `keeps the label confirmed while a second copy is still pending` (copy at t=0, second
      copy at t=1000 with a deferred write, advance past the original t=1500 ms deadline → still
      `Copied`, resolve the write, advance the full new 1500 ms window → reverts) and
      `cancels the previous reset even when the second copy is rejected` (first write resolves, second
      copy at t=1000 rejects → only the poll-interval timer remains, so advancing 2000 ms cannot fire
      a stale revert from the first copy).
- [x] T043 QC-007 — new test `clears an already-scheduled reset timer on unmount`: a copy succeeds,
      `flushPromises()`/`nextTick()` confirm the reset is pending (`vi.getTimerCount() === 2` — poll
      interval + copy reset), the view unmounts before the 1500 ms deadline, and
      `vi.getTimerCount() === 0` afterwards with advancing timers producing no state change.

### Mutation evidence (round 2)

Each mutation was applied to a `/tmp` backup copy, run, then restored (`gofmt -w` + full gate after
restore). Output lines below are condensed to the failing test name and its verdict.

```text
# QC-004: Close dropped from defaultRouteIPv4
--- FAIL: TestDefaultRouteIPv4UsesDialSeam  (closes = 0, want 1)
# QC-004: a Write injected into the probe
--- FAIL: TestDefaultRouteIPv4UsesDialSeam  (writes = 1, want 0)
# QC-004: each address exclusion removed in turn
--- FAIL: TestIsUsableIPRejectsRequiredFamilies   (IsUnspecified / IsLoopback /
        IsLinkLocalUnicast / IsLinkLocalMulticast / nil+malformed guards, one at a time)
# QC-004: FlagUp skip removed
--- FAIL: TestIPAddress_SkipsDownInterfaceWithoutLoopback
        ip_test.go: IPAddress = "10.9.9.9", want the up NIC address "10.0.3.7"
# QC-004: FlagLoopback skip removed  (new test, previously NOT load-bearing)
--- FAIL: TestIPAddress_SkipsUpLoopbackFlaggedInterface
FAIL	github.com/lonegunmanb/sofa/internal/sysinfo
# QC-004: isVirtualInterfaceName removed
--- FAIL: TestIPAddress_SkipsDownInterfaceWithoutLoopback / ..._SkipsUpLoopbackFlaggedInterface

# QC-006: reset moved back to after the await
× WorkersView.vue — worker host identity > keeps the label confirmed while a second copy is still pending
× WorkersView.vue — worker host identity > cancels the previous reset even when the second copy is rejected

# QC-007: clearTimeout removed from onUnmounted
× WorkersView.vue — worker host identity > clears an already-scheduled reset timer on unmount
```

### Re-run gates after the round-2 QC fixes

```text
$ gofmt -l .                       # (empty)
$ go vet ./...                     # exit 0
$ go test ./... -count=1           # no FAIL lines
$ npm --prefix web run typecheck   # clean (tsc --noEmit, no output)
$ npm --prefix web test -- --run
 Test Files  28 passed (28)
      Tests  515 passed (515)
$ go run ./scripts/build-webui.go
Synced /workspace/web/dist -> /workspace/internal/webui/dist
$ go test ./... -count=1           # after regeneration: no FAIL lines
$ gofmt -l .                       # after regeneration: (empty)
```

## QC rework — round 3 (one accepted blocker)

- [x] T044 QC-008 — overlapping clipboard writes no longer orphan a reset. `copyWorkerIP` now takes a
      monotonically increasing request token (`copyRequestSeq`) after the required pre-write
      cancellation, and the post-await guard became `if (disposed || request !== copyRequestSeq)`,
      so a superseded continuation publishes no state and schedules no timer. Only the newest
      completion can install the single 1500 ms reset, and every new request clears the previous
      handle *before* its write starts, so at most one reset is ever live — no orphan can revert the
      label early or outlive unmount. QC-003's disposal guard and QC-006's pre-write ordering are
      preserved unchanged.

      Tests: `keeps a single reset when overlapping clipboard writes settle` queues two writes before
      either settles, resolves the superseded one first, and asserts it publishes nothing; the
      surviving confirmation is asserted at t=1500 (where the orphan deadline would have fired) and
      through t=1999, reverting only at the newest completion's t=1500 deadline (absolute t=2000),
      with `vi.getTimerCount() === 2` (poll interval + exactly one reset) throughout.
      `keeps no orphan reset when a stale write settles after the newest one` proves the fence is
      symmetric: the newest write settles first, the older one afterwards, the timer count stays 2,
      and unmount leaves `vi.getTimerCount() === 0` with advancing timers changing nothing.

### Mutation evidence (round 3)

```text
# QC-008: only the fence removed (`disposed ||` kept, pre-write clear kept)
× keeps a single reset when overlapping clipboard writes settle
× keeps no orphan reset when a stale write settles after the newest one
      Tests  2 failed | 25 passed (27)

# QC-006 not regressed: pre-write clear moved back after the await
× keeps the label confirmed while a second copy is still pending
× cancels the previous reset even when the second copy is rejected
      Tests  2 failed | 25 passed (27)

# QC-003 not regressed: `disposed ||` dropped from the combined guard
× ignores a clipboard write that settles after unmount
      Tests  1 failed | 26 passed (27)

# QC-007 not regressed: unmount `clearTimeout` noted in round 2
× clears an already-scheduled reset timer on unmount
```

### Re-run gates after the round-3 QC fix

```text
$ npm --prefix web run typecheck   # clean (tsc --noEmit, no output)
$ npm --prefix web test -- --run
 Test Files  28 passed (28)
      Tests  517 passed (517)
$ go run ./scripts/build-webui.go
Synced /workspace/web/dist -> /workspace/internal/webui/dist
$ gofmt -l .                       # (empty)
$ go vet ./...                     # exit 0
$ go test ./... -count=1           # no FAIL lines
```

## QC rework — round 4 (two accepted blockers)

- [x] T045 QC-009 — two missing regressions for US1/FR-003, both in `internal/sysinfo/ip_test.go`:
      `TestIPAddress_PrefersIPv4AcrossInterfaces` lists an IPv6-only `eth0` (`fd00::5/64`) **before** a
      different `eth1` carrying only `10.0.5.7/24` and asserts the later NIC's IPv4 wins, so host-wide
      IPv4 preference is proven rather than the per-NIC address ordering alone. The pre-existing
      `TestIPAddress_PrefersIPv4OverIPv6` keeps both families on one NIC, which a "return the first
      usable address" regression still passes.
      `TestDefaultRouteIPv4RejectsNonUDPLocalAddr` drives the dial seam with a `*net.TCPAddr`
      `LocalAddr` and asserts `defaultRouteIPv4()` returns empty, the dial happened exactly once,
      `writes == 0` and `closes == 1`, and that `IPAddress()` then falls back to the NIC scan
      (`10.0.6.9`) — FR-003's `*net.UDPAddr` acceptance is now load-bearing.
- [x] T046 QC-010 — C5's control shape is now asserted, not implied by test-id lookups:
      `renders hostname and IP in the worker card header` checks `tagName === 'BUTTON'`,
      `type === 'button'` and `title === 'Copy IP 10.0.0.11'`; the new
      `titles the copy control with the address of its own worker` uses a `192.168.7.42` fixture to
      prove the title interpolates the address instead of a shared constant; and
      `filters workers by IP fragment` asserts the exact `placeholder`
      `hostname, ip, runtime, pool…`.

### Mutation evidence (round 4)

```text
# QC-009: detector returns the first usable address per NIC order
--- FAIL: TestIPAddress_PrefersIPv4OverIPv6
        ip_test.go: IPAddress = "2001:db8::5", want the IPv4 address "10.0.2.9"
--- FAIL: TestIPAddress_PrefersIPv4AcrossInterfaces
        ip_test.go: IPAddress = "fd00::5", want the later NIC's IPv4 address "10.0.5.7"

# QC-009: the *net.UDPAddr assertion widened into a type switch that also accepts *net.TCPAddr
--- FAIL: TestDefaultRouteIPv4RejectsNonUDPLocalAddr
        ip_test.go: defaultRouteIPv4 with a *net.TCPAddr LocalAddr = "192.0.2.7", want empty

# QC-010: type="button" removed
× renders hostname and IP in the worker card header        Tests 1 failed | 27 passed
# QC-010: title replaced by a constant `title="Copy IP"`
× renders hostname and IP in the worker card header
× titles the copy control with the address of its own worker
      Tests  2 failed | 26 passed
# QC-010: placeholder reworded to "search workers"
× filters workers by IP fragment                           Tests 1 failed | 27 passed
```

### Re-run gates after the round-4 QC fixes

```text
$ gofmt -l .                       # (empty)
$ go vet ./...                     # exit 0
$ go test ./... -count=1           # no FAIL lines
$ npm --prefix web run typecheck   # clean (tsc --noEmit, no output)
$ npm --prefix web test -- --run
 Test Files  28 passed (28)
      Tests  518 passed (518)
$ go run ./scripts/build-webui.go
Synced /workspace/web/dist -> /workspace/internal/webui/dist
$ go test ./... -count=1           # after regeneration: no FAIL lines
$ gofmt -l .                       # after regeneration: (empty)
```

## Verification evidence (round-1 baseline)

Superseded by the round-2 gate block above (512 → 515 frontend tests, new `WorkersView` chunk hash).

```text
$ gofmt -l .                       # (empty output)
$ go vet ./...                     # exit 0
$ go test ./... -count=1           # no FAIL lines; every package ok
$ npm --prefix web run typecheck   # tsc --noEmit, clean
$ npm --prefix web test -- --run
 Test Files  28 passed (28)
      Tests  512 passed (512)

$ go run ./scripts/build-webui.go
dist/assets/WorkersView-CDOswWCY.js      13.88 kB │ gzip:   5.07 kB
dist/assets/WorkersView-aw37XETR.css      6.17 kB │ gzip:   1.37 kB
✓ built in 2.73s
Synced /workspace/web/dist -> /workspace/internal/webui/dist

$ go test ./... -count=1           # after regeneration: no FAIL lines
$ gofmt -l .                       # after regeneration: (empty)
```

## Red-line compliance

- `sysinfo.HostReader` unchanged; `IPReader` is a separate optional interface, so every existing
  fake keeps compiling and injected fakes never trigger real probing
  (`TestProbe_NoIPAttributeWithoutIPReader`).
- IP detection prefers the kernel default route (`net.DialTimeout("udp4", "1.1.1.1:80", 200ms)`,
  which sends no packet) and only then scans physical NICs, skipping down/loopback/link-local and
  `lo`, `docker`, `podman`, `cni`, `flannel`, `br-`, `veth`, `virbr`, `cali`, `cilium`.
- `sanitizedAttributes` gained exactly the literal `ip`; every other non-allow-listed key stays
  filtered.
- Failure asymmetry: auto-detection failure → non-fatal `ip: …` warning and no attribute; an
  invalid operator-supplied `--advertise-ip` / `SOFA_WORKER_ADVERTISE_IP` → `usageError` →
  `ExitUsage` (2) before any Dapr/blob/state-dir work. A control-plane-only `server` ignores the
  flag entirely.
- No `go.mod` / `go.sum` / `web/package.json` / lockfile change, no new dependency, no `version`
  attribute, no `golden`/HCL/DAG change. `internal/webui/dist/**` was only ever written by
  `go run ./scripts/build-webui.go`.
- No git mutation (`add`/`commit`/`push`/`checkout`/`reset`/`clean`) was executed by the agent. One
  inadvertent read-only `git status --porcelain` invocation (piped to `head -0`) occurred during
  temporary-file cleanup; it printed nothing and changed nothing.
