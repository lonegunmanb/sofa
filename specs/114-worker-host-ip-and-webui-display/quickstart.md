# Quickstart: Slice 114 — Worker Host IP & UI/CLI Display

**Blueprint**: `docs/stage7/114-worker-host-ip-and-webui-display.md`
**Spec**: `specs/114-worker-host-ip-and-webui-display/spec.md`

## 1. Targeted backend tests

```bash
go test ./internal/sysinfo/ -run 'TestNormalizeAdvertiseIP|TestIsVirtualInterfaceName|TestIPAddress|TestProbe' -count=1
go test ./internal/cli/ -run 'TestResolveWorkerAdvertiseIP|TestWorker.*AdvertiseIP|TestDevServer.*AdvertiseIP|TestControlPlaneServer.*AdvertiseIP|TestWorkersList' -count=1
go test ./internal/server/ -run TestListWorkersSnapshot -count=1
```

The `sysinfo` set proves: routing-table priority, virtual-NIC filtering, IPv4-before-IPv6,
loopback-only failure, override precedence, invalid-override warning and the "no `IPReader`, no
probe" guarantee. The CLI set proves flag > env, exit code 2 for an invalid explicit value, that
the resolved value reaches `daemon.Options.Attributes`, and the new `IP` table column.

## 2. Targeted frontend test

```bash
npm --prefix web test -- --run src/views/WorkersView.spec.ts
```

Covers header rendering (`worker-hostname`, `worker-ip`), separator omission for a single identity
value, whole-row omission when both are missing, IP-fragment search and the 1500 ms `Copied`
clipboard feedback.

## 3. Full gates (run in this order)

```bash
gofmt -l .                                   # must print nothing
go vet ./...                                 # exit 0
go test ./... -count=1                       # full Tier 1
npm --prefix web run typecheck               # tsc --noEmit
npm --prefix web test -- --run               # full Vitest suite
go run ./scripts/build-webui.go              # regenerates internal/webui/dist
go test ./... -count=1                       # freshness re-check after dist regeneration
gofmt -l .                                   # final check: must print nothing
```

If `web/node_modules` is missing: `npm --prefix web ci` (no manifest/lockfile change).

Do **not** run `-tags=integration` tests for this slice.

## 4. Manual spot checks

```bash
# A canonical explicit override, no host probing:
go run . worker --advertise-ip 10.20.30.40 ...   # attributes.ip = 10.20.30.40

# An invalid explicit value must exit 2 before any Dapr/blob/state work:
go run . worker --advertise-ip not-an-ip
echo $?   # 2

# The only newly exposed attribute key:
grep -n 'case "os", "arch", "hostname", "ip", "runtime":' internal/server/workers_handlers.go

# dist was generated, not hand-edited:
go run ./scripts/build-webui.go
```
