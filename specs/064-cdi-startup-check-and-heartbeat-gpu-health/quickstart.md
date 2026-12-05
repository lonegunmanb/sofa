# Quickstart

```bash
# A GPU host with a generated CDI spec: normal startup
sudo nvidia-ctk cdi generate --output=/etc/cdi/nvidia.yaml
sofa worker

# Same host, no CDI spec: standalone worker fails fast with the remediation message
sofa worker
# NVIDIA GPU detected on host, but container CDI specification for "nvidia.com/gpu" was not
# found in /etc/cdi or /var/run/cdi; generate it with "sudo nvidia-ctk cdi generate
# --output=/etc/cdi/nvidia.yaml" or pass --disable-gpu to start as a CPU-only worker

# Deliberate CPU-only node (no probe, no CDI check, no 30s re-probe)
sofa worker --disable-gpu

# Single-node dev stack on a laptop whose container runtime cannot see the GPU:
# boots, prints one warning, drops GPU devices, control plane unaffected
sofa server --dev
sofa server --dev --disable-gpu
```

Rules:

- `--disable-gpu` on `sofa worker` and `sofa server` reports zero devices, forever.
- `sofa server --dev` degrades; a standalone `sofa worker` fails. Same detection, different
  policy (see `specs/.../contracts/cdi-validation.md`).
- Pure `host`-mode nodes (no `docker`/`nerdctl`/`podman` detected) skip CDI validation.
- Every 5s heartbeat carries the latest devices; the host is re-probed every 30s
  (`DefaultDeviceHealthInterval`), and a card that turns unhealthy flips
  `healthy=false` + `health_desc` in the registry without revoking leases or marking the
  process `DEAD`.
- Read the refreshed health through the registry: `ProcessRegistry.ListProcesses` returns each
  process with its `devices`. There is no `sofa worker list` command, no `GET /api/v1/workers`
  endpoint and no dashboard worker view in this slice — that observability surface is out of
  scope and deferred to slice `067`.

Verify:

```bash
go test ./internal/sysinfo ./internal/worker/daemon ./internal/actor/registry ./internal/cli -count=1
```
