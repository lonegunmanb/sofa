# Quickstart: `sandbox` scheduling HCL

**Feature Directory**: `specs/060-sandbox-resources-devices-constraints-hcl/`

## Verify the slice

```bash
cd /workspace

gofmt -l .                                                    # must print nothing
go vet ./...                                                  # must exit 0
go test ./internal/sandbox/spec ./internal/planner ./internal/actor/run -count=1
go test ./... -count=1                                        # full Tier 1 suite
```

Write-set containment check:

```bash
git status --porcelain | grep -vE '^(.. )?(specs/060-|internal/sandbox/spec/|internal/planner/(export|sandbox)|internal/actor/run/(run_actor|container_nesting_decode)|docs/hcl-contract)' || echo clean
```

Frozen `Value()` shape check (no new attribute):

```bash
grep -n 'type':\? . /dev/null 2>/dev/null || true
go test ./internal/sandbox/spec -run 'TestSandboxBlockSchedulingKeepsValueShape' -v -count=1
```

## Observe the behaviour

```bash
go test ./internal/sandbox/spec -run 'TestSandboxBlockScheduling|TestSandboxConfigValidateScheduling|TestCloneSandboxConfigDeepCopiesScheduling' -v -count=1
go test ./internal/planner -run 'TestSandboxPlannerHostResourcesAccepted|TestSandboxPlannerDynamicConstraintBlocks|TestSandboxPlannerRejectsDynamicDeviceBlocks|TestExportPlanSchedulingRoundTrip' -v -count=1
go test ./internal/actor/run -run 'TestDecodeSandboxFromPlanConfig' -v -count=1
```

## Tiny example

```hcl
sandbox "gpu_env" {
  runtime = "podman"
  image   = "ghcr.io/lonegunmanb/sofa-go:1.27"

  constraint {
    attribute = "os"
    value     = "linux"
  }

  resources {
    cpus   = "8"
    memory = "32g"

    device "nvidia/gpu" {
      count = 2

      constraint {
        attribute = "memory"
        operator  = ">="
        value     = "40g"
      }
    }
  }
}
```

Expected decoded spec:

```go
SandboxConfig{
    Runtime: "podman",
    Image:   "ghcr.io/lonegunmanb/sofa-go:1.27",
    Network: "bridge",
    Constraints: []ConstraintSpec{{Attribute: "os", Operator: "=", Value: "linux"}},
    Resources: &ResourcesSpec{
        CPUs: "8", Memory: "32g",
        Devices: []DeviceSpec{{Name: "nvidia/gpu", Count: 2,
            Constraints: []ConstraintSpec{{Attribute: "memory", Operator: ">=", Value: "40g"}}}},
    },
}
```

`Value()` still exposes only `address, kind, name, runtime, image, network`.
