# Registry Capacity Fields Contract

Additive fields on `RegisterProcessReq` and `ProcessRecord`:

```go
TotalMilliCPU          int64             `json:"total_milli_cpu"`
AllocatableMilliCPU    int64             `json:"allocatable_milli_cpu"`
TotalMemoryBytes       uint64            `json:"total_memory_bytes"`
AllocatableMemoryBytes uint64            `json:"allocatable_memory_bytes"`
Attributes             map[string]string `json:"attributes,omitempty"`
```

Rules:

1. `RegisterProcess` copies all fields on create and overwrites them on the existing-record
   update path (except `RegisteredAt`).
2. `Attributes` is deep-cloned (new map) when written into state and when a
   `ProcessRecord` is returned, so callers cannot mutate persisted state by aliasing.
3. Zero values remain valid for backward compatibility with process records persisted
   before this slice.
