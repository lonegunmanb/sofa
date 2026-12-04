# Quickstart

```bash
# Report every NVIDIA card (physical, or MIG slices when MIG is enabled)
sofa worker

# Ignore one physical card and one MIG UUID (comma-separated)
sofa worker --ignored-gpu-ids GPU-11111111-...,MIG-22222222-...

# Repeatable form, merged with the comma-separated form
sofa worker --ignored-gpu-ids GPU-11111111-... --ignored-gpu-ids MIG-33333333-...

# Same flag on the all-in-one single-node stack
sofa server --dev --ignored-gpu-ids GPU-11111111-...
```

Rules:

- `--ignored-gpu-ids` values are trimmed and matched case-insensitively.
- Ignoring a MIG-enabled parent UUID drops the parent and all of its MIG children.
- Ignoring a single `MIG-…` UUID drops only that partition.
- A missing `nvidia-smi` (or missing Apple tools) is silent: the node registers with no GPU
  devices and no error.
- A probe failure is a warning, never a startup failure.