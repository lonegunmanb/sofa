# Quickstart: Slice 061 — Distributed Host Sandbox Dual Guard

**Feature Directory**: `specs/061-distributed-host-sandbox-dual-guard/`

## 1. Build

```bash
go build ./...
```

## 2. Single node (unchanged behaviour — INV-1)

```bash
sofa server --dev
```

`--dev` forces both `server.Config.AllowHostSandbox` and the embedded
`daemon.Options.AllowHostSandbox` to `true`, and the co-located worker advertises
`runtime = container,host` in its process attributes. A host plan is created (201) and
dispatched exactly as before this slice.

## 3. Distributed: dual opt-in

Control plane (admission policy):

```bash
# either of these admits host plans; --dev also works but is single-node
sofa server --listen 0.0.0.0:8080 --api-token "$SOFA_API_TOKEN" --allow-host-sandbox
SOFA_ALLOW_HOST_SANDBOX=true sofa server --listen 0.0.0.0:8080 --api-token "$SOFA_API_TOKEN"
```

Worker (per-machine execution authorisation — explicit flag only):

```bash
sofa worker --allow-host-sandbox --state-dir /var/lib/sofa
```

Verify the capability advertisement:

```bash
sofa workers list      # attributes.runtime should be "container,host"
```

## 4. Failure modes and their remedies

| Symptom | Cause | Remedy |
| --- | --- | --- |
| `422 sandbox runtime "host" requires "sofa server --dev" or "--allow-host-sandbox"` | server without the flag | restart the server with `--allow-host-sandbox` |
| Run created (201) but node stays `WAITING_WORKER` / queued forever | no worker advertises the capability | start a worker with `--allow-host-sandbox` |
| `daemon: sandbox "dev-env" uses runtime "host", which requires "sofa server --dev" or "sofa worker --allow-host-sandbox"` | claim reached a non-capable worker (should be impossible with correct registration; check for a worker whose flag was removed at runtime) | restart that worker with the flag or drain it |
| Host task scheduled onto an unexpected OS/arch | heterogeneous host pool | keep the host pool homogeneous per task class (`research.md` R4) and split plans per platform |

## 5. Targeted verification

```bash
go test ./internal/actor/registry/... -run 'HostSandbox|AllowHost' -count=1 -v
go test ./internal/worker/daemon/... -run 'HostSandbox' -count=1 -v
go test ./internal/server/... -run 'HostSandboxGuard' -count=1 -v
go test ./internal/cli/... -run 'AllowHostSandbox|HostSandbox' -count=1 -v
```

## 6. Full gates

```bash
gofmt -l .                    # must print nothing
go vet ./...                  # must exit 0
go test ./... -count=1        # must exit 0
go run ./scripts/build-webui.go   # no-op: web/ is untouched
```
