# Registry Devices Contract

Additive field on `RegisterProcessReq` and `ProcessRecord`:

```go
Devices []wontonsched.NodeDeviceGroup `json:"devices,omitempty"`
```

Rules:

1. `RegisterProcess` writes `cloneDeviceGroups(req.Devices)` on the create path and overwrites
   `existing.Devices = cloneDeviceGroups(req.Devices)` on the update path (every other
   lifecycle field is unchanged).
2. `ListProcesses` returns `cloneDeviceGroups(p.Devices)` so callers cannot mutate persisted
   state by aliasing.
3. `cloneDeviceGroups` deep-copies: the outer slice, each group's `Attributes` map, and each
   group's `Instances` slice.
4. `nil`/empty stays `nil` (omitted by `omitempty`), so records persisted before this slice
   remain readable.

## Round-trip guarantee

`Devices` survives JSON marshal/unmarshal unchanged, including `healthy:false` instances and
their `health_desc`. This is exercised by `TestRegisterProcessPersistsDeviceGroups`, which
asserts the `devices` key and the unhealthy flag through the JSON-backed state manager.