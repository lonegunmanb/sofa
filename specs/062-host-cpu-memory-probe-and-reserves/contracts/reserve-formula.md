# Reserve Formula Contract

`ComputeCapacity(info HostInfo, opts ReserveOptions) (Capacity, error)`.

## Memory

```
raw := strings.TrimSpace(opts.MemoryReserve)
if raw == ""        -> reserve = min(1<<30, info.TotalMemoryBytes / 10)
else if raw == "0"  -> reserve = 0
else                -> reserve = uint64(wontonsched.ParseMemoryBytes(raw))
```

Validation: `reserve >= info.TotalMemoryBytes` ⇒ error.
`AllocatableMemoryBytes = TotalMemoryBytes - ReserveMemoryBytes`.

## CPU

```
raw := strings.TrimSpace(opts.CPUReserve)
if raw == "" || raw == "0" -> reserve = 0
else                       -> reserve = wontonsched.ParseMilliCPU(raw)
```

Validation: `reserve >= info.TotalMilliCPU` ⇒ error.
`AllocatableMilliCPU = TotalMilliCPU - ReserveMilliCPU`.

## Errors

- Invalid literal: wrapped `wontonsched` parse error naming `--memory-reserve` /
  `--cpu-reserve`.
- Equal or greater reserve: `sysinfo: memory reserve %d bytes must be less than total
  memory %d bytes` / `sysinfo: cpu reserve %d milli-cpu must be less than total %d`.
