# Quickstart: `internal/third_party/wontonsched` Device Models + `DeviceAccounter`

**Feature Directory**: `specs/059-wontonsched-device-accounter/`

## Verify the slice

```bash
cd /workspace

gofmt -l .                                                   # must print nothing
go vet ./...                                                 # must exit 0
go test ./internal/third_party/wontonsched/ -count=1 -race
go test ./... -count=1                                       # full Tier 1 suite
```

Licence and isolation gates:

```bash
# every new Go file must carry the MPL-2.0 SPDX header
grep -L 'SPDX-License-Identifier: MPL-2.0' \
  internal/third_party/wontonsched/devices.go \
  internal/third_party/wontonsched/devices_test.go \
  internal/third_party/wontonsched/device_accounter.go \
  internal/third_party/wontonsched/device_accounter_test.go   # prints nothing

# no dependency or licence churn
git diff --stat go.mod go.sum internal/third_party/wontonsched/LICENSE   # empty

# no runtime imports
grep -nE '"(os/exec|net|time|math/rand)"' \
  internal/third_party/wontonsched/devices*.go \
  internal/third_party/wontonsched/device_accounter*.go       # prints nothing

# coverage sanity
go test ./internal/third_party/wontonsched/ -cover -count=1   # >= 90%
```

## Observe the behaviour

```bash
go test ./internal/third_party/wontonsched/ -run 'TestParseDeviceName|TestNodeDeviceGroup' -v -count=1
go test ./internal/third_party/wontonsched/ -run 'TestAssign|TestNewDeviceAccounter' -v -count=1
```

## Usage snippet for slice `066` (`ClaimSlot`)

```go
groups := []wontonsched.NodeDeviceGroup{{
    Vendor: "nvidia", Type: "gpu", Model: "NVIDIA H100 80GB HBM3",
    Attributes: map[string]string{"memory": "85899345920", "is_mig": "false"},
    Instances: []wontonsched.DeviceInstance{
        {ID: "GPU-0", Healthy: true},
        {ID: "GPU-1", Healthy: true},
    },
}}

acc := wontonsched.NewDeviceAccounter(groups, activeLeaseDeviceIDs)
assignments, fit := acc.Assign([]wontonsched.RequestedDevice{{
    Name:  "nvidia/gpu",
    Count: 1,
    Constraints: []wontonsched.Constraint{
        {LTarget: "memory", Operand: ">=", RTarget: "40g"},
    },
    Affinities: []wontonsched.Affinity{{
        Constraint: wontonsched.Constraint{LTarget: "model", Operand: "regexp", RTarget: "H100"},
        Weight:     80,
    }},
}})
if !fit {
    return fmt.Errorf("no healthy GPU satisfies the request")
}
// assignments[0].DeviceIDs == ["GPU-0"]
```
