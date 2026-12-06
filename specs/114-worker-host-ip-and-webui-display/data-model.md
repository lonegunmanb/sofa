# Data Model: Slice 114

## 1. `attributes["ip"]`

| Aspect | Rule |
|--------|------|
| Key | literal `ip` inside `HostInfo.Attributes` / `registry.ProcessRecord.Attributes` |
| Absent | detection failed, no explicit value, or the injected reader is not an `IPReader` |
| Present | canonical IP text only; never a CIDR, port, hostname or empty string |
| Canonical form | `netip.ParseAddr(x).Unmap().String()` → IPv4 dotted quad for v4/v4-mapped, RFC 5952 for v6 |
| Examples | `10.20.30.40`, `fd00::1`, `::ffff:10.0.0.7` → `10.0.0.7` |
| Never | `""`, `"10.0.0.1:8080"`, `"10.0.0.1/24"`, `"localhost"` |

`Probe` (`internal/sysinfo/probe.go`):

```
AdvertiseIP trimmed != ""  ── NormalizeAdvertiseIP ok    ──► attrs["ip"] = normalized
                           └─ error                      ──► Warnings += "ip: <err>"
AdvertiseIP trimmed == ""  ── reader implements IPReader ──► IPAddress()
                              ├─ err                      ──► Warnings += "ip: <err>"
                              └─ trimmed value != ""      ──► attrs["ip"] = trimmed
                           └─ reader is HostReader only  ──► nothing (no probe)
```

## 2. `ProbeOptions.AdvertiseIP`

| Field | Type | Semantics |
|-------|------|-----------|
| `AdvertiseIP` | `string` | Explicit override. Trimmed empty ⇒ automatic detection. Invalid non-empty ⇒ warning + omitted key (the CLI already rejected it earlier). |

## 3. `IPReader`

```go
type IPReader interface {
    IPAddress() (string, error)
}
```

- Implemented by `defaultHostReader` (all GOOS).
- Optional: `Probe` type-asserts; it is *not* embedded in `HostReader`.
- Error contract: `no non-loopback host IP found` when route + interface scan both fail.

## 4. `ResolveWorkerAdvertiseIP` precedence matrix

| `--advertise-ip` | `SOFA_WORKER_ADVERTISE_IP` | Result |
|------------------|----------------------------|--------|
| `10.0.0.2` | `10.0.0.3` | `10.0.0.2`, nil |
| unset | `10.0.0.3` | `10.0.0.3`, nil |
| `"   "` | `10.0.0.3` | `10.0.0.3`, nil |
| unset / `"   "` | unset / `"   "` | `""`, nil (auto-detect) |
| `not-an-ip` | anything | error mentioning `--advertise-ip` → exit 2 |
| unset | `not-an-ip` | error mentioning `SOFA_WORKER_ADVERTISE_IP` → exit 2 |
| any | any (nil `lookup`) | env lookup skipped, no panic |

`lookup` is `lookupEnvFunc(opts)`; a nil function is treated as "env absent".

## 5. Warning shape

```text
ip: no non-loopback host IP found
ip: parse IP address: ParseAddr("not-an-ip"): unexpected character
```

Appended to `HostInfo.Warnings`; the CLI prints it as
`sofa worker: warning: <warning>` / `sofa server: warning: <warning>`. Never fatal.

## 6. `sofa workers` display model

| Field | Source | Missing |
|-------|--------|---------|
| `PROCESS_ID` | `worker.process_id` | — |
| `HOST/OS` | `attributes.hostname` (fallback `process_id`) + `/` + `attributes.os` (fallback `-`) | — |
| `IP` | `TrimSpace(attributes.ip)` | `-` |
| `STATUS` | `worker.status` | — |
| `CPU (USED/ALLOC)` | lease sum / allocatable, `%.1f` cores | `0.0` |
| `MEMORY (USED/ALLOC)` | lease sum / allocatable, `%.1f` GiB | `0.0` |
| `GPUS (USED/HEALTHY/TOTAL)` | device list | `0/0/0` |
| `NOTES` | `reserved-queue-#1`, `host-enabled` | `-` |

## 7. Dashboard display model

| Element | Test id | Rule |
|---------|---------|------|
| Host meta row | `worker-host-meta` | rendered only when `hostname` or `ip` is non-empty |
| Hostname | `worker-hostname` | trimmed `attributes.hostname`, ellipsis |
| Separator | — | `·` only when **both** exist |
| IP button | `worker-ip` | trimmed `attributes.ip`, `title="Copy IP <ip>"`, label `Copied` for 1500 ms |
| Search haystack | `keyword-filter` | adds `attributes.ip` |
| Placeholder | — | `hostname, ip, runtime, pool…` |

## 8. Failure matrix (end to end)

| Source | Worker starts? | `attributes.ip` | Exit code |
|--------|----------------|-----------------|-----------|
| Auto, route hit | yes | route address | 0 |
| Auto, NIC scan hit | yes | first physical IPv4/IPv6 | 0 |
| Auto, nothing usable | yes | absent (`ip: ` warning) | 0 |
| `--advertise-ip` valid | yes | canonical value | 0 |
| `--advertise-ip` invalid | no | absent | 2 (`ExitUsage`) |
| `SOFA_WORKER_ADVERTISE_IP` invalid | no | absent | 2 (`ExitUsage`) |
| `server` without `--dev` | yes | n/a (no worker) | 0 / unrelated error |
