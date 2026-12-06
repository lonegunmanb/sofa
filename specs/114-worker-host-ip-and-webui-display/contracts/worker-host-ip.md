# Contract: Worker Host IP

## C1 — `sysinfo.Probe`

- `ProbeOptions.AdvertiseIP string` is added; the zero value means "auto-detect".
- `Probe` writes `attributes["ip"]` only when a canonical, non-empty value is available.
- `IPReader interface { IPAddress() (string, error) }` is optional. `Probe` must type-assert:
  a `HostReader` that is not an `IPReader` is never asked for an IP.
- Detection failure is non-fatal: `HostInfo.Warnings` gains one entry prefixed `ip: ` and
  `attributes["ip"]` stays absent. `Probe`'s returned error is unchanged in meaning
  (memory probe only).
- Output is canonical for **both** sources: an `AdvertiseIP` override *and* an optional
  `IPReader`'s non-blank result run through `NormalizeAdvertiseIP`. Non-canonical reader output
  (`::ffff:10.0.0.7`) is unmapped, and reader output that is not an IP (`not-an-ip`) is treated as
  a non-fatal `ip: ` warning with the key omitted — it is never published verbatim.
- `NormalizeAdvertiseIP("")` / `NormalizeAdvertiseIP("   ")` → `("", nil)`;
  `NormalizeAdvertiseIP("  fd00::1  ")` → `"fd00::1"`;
  `NormalizeAdvertiseIP("::ffff:10.0.0.7")` → `"10.0.0.7"`;
  invalid input → non-nil error containing `parse IP address`.

## C2 — CLI flags, env and exit codes

| Command | `--advertise-ip` | `SOFA_WORKER_ADVERTISE_IP` | Behavior |
|---------|------------------|----------------------------|----------|
| `sofa worker` | honored | honored (flag wins) | value → `ProbeOptions.AdvertiseIP` |
| `sofa server --dev` | honored | honored (flag wins) | value → co-located worker `ProbeOptions.AdvertiseIP` |
| `sofa server` (control plane only) | parsed, **ignored** | **ignored** | never validated, never probed |

- Invalid explicit value (flag or env, non-empty after trim) ⇒ `&usageError` ⇒ `ExitUsage` (2).
- The check runs inside `RunE` immediately after `lookupEnvFunc(opts)` — before every other
  validation (stall timeout, host sandbox, scheduler algorithm, listener security) as well as
  before blob store construction, state dir creation and Dapr connection. An invalid IP is
  therefore a deterministic `ExitUsage` even when another startup check would also fail.
- Error text never mentions Dapr.
- For `sofa server --dev` the value is resolved (and may fail) in a `dev`-gated block at that same
  point; a control-plane-only `server` never enters that block, so it ignores both the flag and
  the env value entirely.
- Flag description (worker):
  `IP address advertised to the control plane and UI (overrides auto-detection; env SOFA_WORKER_ADVERTISE_IP)`.
- `EnvWorkerAdvertiseIP = "SOFA_WORKER_ADVERTISE_IP"` is exported for tests and docs.

## C3 — `GET /api/v1/workers`

`sanitizedAttributes` allow-list becomes exactly:

```go
case "os", "arch", "hostname", "ip", "runtime":
```

plus the pre-existing `meta.` prefix branch. Everything else — `env.*`, `AWS_SECRET_ACCESS_KEY`,
`cpu.cores`, `memory.total`, any future key — is dropped. `attributes["ip"]` is a plain string.

## C4 — `sofa workers` table

```text
PROCESS_ID	HOST/OS	IP	STATUS	CPU (USED/ALLOC)	MEMORY (USED/ALLOC)	GPUS (USED/HEALTHY/TOTAL)	NOTES
```

- Column order is fixed: `IP` sits between `HOST/OS` and `STATUS`.
- `workerIP` returns `strings.TrimSpace(attributes["ip"])`, else `-`.
- Rendering stays `text/tabwriter`-aligned; the pending-queue section is unchanged.

## C5 — Dashboard (`WorkersView.vue`)

| Test id | Behavior |
|---------|----------|
| `worker-host-meta` | rendered iff `hostname` or `ip` is non-empty |
| `worker-hostname` | trimmed hostname text (ellipsis when long) |
| `worker-ip` | `<button type="button">` with `title="Copy IP <ip>"`; text `ip` or `Copied` |
| `keyword-filter` | haystack includes `attributes.ip`; placeholder `hostname, ip, runtime, pool…` |

- The `·` separator is rendered only when both values exist.
- The control shape is part of the contract and must be asserted, not implied by test-id lookups:
  `worker-ip` is a real `<button>` element with `type="button"` (so it never acts as an implicit
  submit inside surrounding markup) and its `title` is `Copy IP <ip>` interpolating **that worker's**
  address, not a shared constant.
- `keyword-filter` is an `<input>` whose `placeholder` is exactly `hostname, ip, runtime, pool…`.
- Clicking `worker-ip` calls `navigator.clipboard.writeText(ip)` and shows `Copied` for 1500 ms.
- When `navigator.clipboard?.writeText` is unavailable the click is a no-op (no throw).
- The reset timer is cleared **before** every new supported copy starts, i.e. immediately after the
  `!ip || typeof writeText !== 'function'` guard and before `await navigator.clipboard.writeText(ip)`
  — not after it. A copy begun while a previous reset is still armed must therefore cancel that
  reset even if its own write is still pending or later rejects.
- The reset timer is cleared on unmount, including an already-scheduled reset (a successful copy
  followed by an unmount before the 1500 ms deadline leaves zero timers).
- A `writeText` promise that settles **after** unmount must not write state or schedule a reset
  timer: the continuation re-checks disposal immediately after the await.
- Overlapping copies: two clicks whose writes are both still in flight must never install two resets.
  Each `copyWorkerIP` invocation takes a monotonically increasing request token, and a continuation
  whose token is stale publishes no state and schedules no timer, so only the newest completion owns
  the single 1500 ms window. A superseded write therefore cannot revert the label early (its own
  deadline never gets armed) and cannot leave a reset that survives unmount.

## C6 — Non-goals

- No `sysinfo.HostReader` method additions.
- No `version` attribute or binary version field.
- No new Go or npm dependency; no manifest/lockfile edit.
- No change to `web/src/api/types.ts`.
- No change to `internal/webui/dist` by hand — regeneration only through
  `go run ./scripts/build-webui.go`.
- No `golden`/HCL/variable/DAG behavior change.
