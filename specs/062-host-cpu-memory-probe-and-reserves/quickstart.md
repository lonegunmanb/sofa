# Quickstart

```bash
# Default safety reserve: min(1 GiB, 10% of physical RAM)
sofa worker

# Explicit reserve: 2 GiB RAM, half a core
sofa worker --memory-reserve 2g --cpu-reserve 0.5

# Disable reservations entirely
sofa worker --memory-reserve 0 --cpu-reserve 0

# Operator labels become meta.<key> node attributes
sofa worker --meta pool=gpu-ci --meta rack=a1

# Same knobs for the all-in-one single-node stack
sofa server --dev --memory-reserve 1g --meta pool=dev
```

Validation rules:

- `--memory-reserve` supports `0` and `b/k/m/g` binary suffixes.
- `--cpu-reserve` supports decimal cores (`0.5` = 500 milli-CPU).
- `--meta` is `key=value`; keys must match `^[a-zA-Z0-9_.-]+$`.
- A reserve equal to or greater than the physical total fails startup.
