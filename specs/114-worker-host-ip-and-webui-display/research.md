# Research: Slice 114

## R1 — Why does a UDP dial reveal the primary IP without sending a packet?

`net.DialTimeout("udp4", "1.1.1.1:80", …)` performs only `socket()` + `connect()`. For UDP,
`connect()` does not transmit anything: it resolves the destination against the kernel routing
table and binds the source address that the default route would use. `LocalAddr()` therefore
reports the interface address that the OS itself would put on outbound traffic — exactly the
address an operator needs to reach the machine.

**Decision**: probe the route first, and answer from `LocalAddr().(*net.UDPAddr).IP`.
`1.1.1.1:80` is a stable anycast destination that requires no DNS; the 200 ms timeout bounds the
worst case on an offline host and never blocks startup.

**Why not `net.Interfaces()` first**: interface enumeration returns interfaces in an OS-defined
order (often lexical on Linux), so the "first non-loopback" entry on a Docker host is frequently
`docker0` or a `veth` pair. The routing table encodes the operator's actual intent.

## R2 — Virtual NIC filtering and IPv4-before-IPv6

The fallback scan must still work offline, on air-gapped GPU boxes and on macOS/Windows, where the
route probe can fail while a physical NIC is up. Filtering rules:

- `net.FlagUp` required, `net.FlagLoopback` rejected.
- `isVirtualInterfaceName` rejects the container/bridge/overlay families seen in the field:
  `docker*`, `podman*`, `cni*`, `flannel*`, `br-*` (Docker bridges), `veth*` (namespace pairs),
  `virbr*` (libvirt), `cali*`/`cilium*` (Calico/Cilium). `lo` is matched **exactly** so a future
  `longhaul0` or `lon1` NIC is not swallowed by a prefix rule.
- Address-level rejection: unspecified, loopback, link-local unicast (`169.254/16`, `fe80::/10`)
  and link-local multicast.
- IPv4 is preferred because it is universally routable from the control plane; a global
  (non-link-local) IPv6 is returned only when no IPv4 exists.

**Decision**: collect the first usable IPv4 across all physical NICs; keep the first usable IPv6
as fallback; otherwise return `""` so `IPAddress()` reports `no non-loopback host IP found`.

## R3 — Composition (optional interface) instead of extending `HostReader`

`HostReader` is implemented by `fakeReader` (`internal/sysinfo/probe_test.go`),
`cliFakeReader`, and `recordingReader` (`internal/cli/worker_cmd_test.go`). Adding a method to the
interface would break all of them and force every test double to fabricate an IP.

**Decision**: declare a separate `IPReader` and type-assert in `Probe`:
`if ipReader, ok := reader.(IPReader); ok`. `defaultHostReader` (both build-tag variants) gets the
method through `ip.go`, which is build-tag-free. Injected fakes that do not implement `IPReader`
are therefore *never* probed — no unit test can accidentally hit real networking.

## R4 — Precedence and whitespace handling

Two independent operator inputs exist: the flag (highest), the environment variable
(`SOFA_WORKER_ADVERTISE_IP`), then auto-detection. Operators paste values from `ifconfig`, which
carries leading/trailing spaces.

**Decision**: `strings.TrimSpace` at every level; a whitespace-only flag is "unset" and lets the
env win; a whitespace-only env is "unset" and lets auto-detection run. `NormalizeAdvertiseIP`
trims again and canonicalizes with `netip.ParseAddr(...).Unmap().String()`.

## R5 — Failure matrix

| Situation | Behavior |
|-----------|----------|
| No explicit value, detection succeeds | `attributes["ip"] = <canonical>` |
| No explicit value, detection fails | `info.Warnings += "ip: <err>"`, key omitted, worker starts |
| Explicit value is valid | canonical value, detection skipped entirely |
| Explicit value is invalid (flag or env) | `&usageError` → exit 2 before Dapr/blob/state-dir |
| `ProbeOptions.AdvertiseIP` invalid (library caller) | warning `ip: parse IP address: …`, key omitted |
| `server` without `--dev` | flag/env ignored; never validated, never probed |

Asymmetric on purpose: a broken *guess* must not stop a worker, but a broken *instruction* must
not be silently ignored.

## R6 — Allow-list threat model

`registry.ProcessRecord.Attributes` may contain arbitrary worker-side keys (environment snapshots,
credential names, hardware detail). `sanitizedAttributes` is the only gate before JSON.

**Decision**: add the single literal `"ip"` to the existing `case` list. No prefix rule, no
wildcard, no `map` copy: a key must match exactly, and `meta.*` keeps its own existing branch.

## R7 — Clipboard UX and jsdom/fake-timer testing

`navigator.clipboard` is absent in jsdom and in insecure (http + non-localhost) contexts. The
button must therefore be inert instead of throwing. A 1500 ms label reset gives feedback without a
toast framework; a single module-level timer handle avoids stacked timeouts when copying twice.

**Decision**: guard `navigator.clipboard?.writeText`, `await` inside `try/catch`, store
`copiedIPWorkerId` plus one `window.setTimeout` handle, and clear it in the existing
`onUnmounted`. Tests define `navigator.clipboard` with `Object.defineProperty`, run
`vi.useFakeTimers()` and advance 1500 ms.
