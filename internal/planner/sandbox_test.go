package planner

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/lonegunmanb/sofa/internal/config"
	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
	"github.com/stretchr/testify/require"
)

func TestSandboxPlansWithSafeDefaults(t *testing.T) {
	dir := t.TempDir()
	writePlannerFile(t, filepath.Join(dir, "workflow.sofa.hcl"), `
sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"

  mount {
    source = "/cache"
    target = "/go/pkg/mod"
  }

  resources {
    cpus   = "0.5"
    memory = "2g"
  }
}

output "network" {
  value = sandbox.go_env.network
}
`)

	cfg := newTestPlanner(t, dir, nil)
	initPlanner(t, cfg, dir)
	require.NoError(t, cfg.RunPlan())
	require.Equal(t, "bridge", cfg.Outputs()[0].Value.AsString())

	var block *sandboxspec.SandboxBlock
	for _, vertex := range cfg.GetVertices() {
		if candidate, ok := vertex.(*sandboxspec.SandboxBlock); ok {
			block = candidate
		}
	}
	require.NotNil(t, block)
	require.Equal(t, "bridge", block.SandboxConfig().Network)
}

func TestSandboxNetworkNullDefaultsToBridgeAndExplicitNonePreserved(t *testing.T) {
	dir := t.TempDir()
	writePlannerFile(t, filepath.Join(dir, "workflow.sofa.hcl"), `
sandbox "null_net" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
  network = null
}

sandbox "isolated" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
  network = "none"
}

output "null_net" {
  value = sandbox.null_net.network
}

output "isolated" {
  value = sandbox.isolated.network
}
`)

	cfg := newTestPlanner(t, dir, nil)
	initPlanner(t, cfg, dir)
	require.NoError(t, cfg.RunPlan())

	outputs := make(map[string]string, len(cfg.Outputs()))
	for _, out := range cfg.Outputs() {
		outputs[out.Name] = out.Value.AsString()
	}
	require.Equal(t, "bridge", outputs["null_net"])
	require.Equal(t, "none", outputs["isolated"])
}

func TestSandboxRejectsUnsafeConfiguration(t *testing.T) {
	tests := []struct {
		name string
		body string
		want string
	}{
		{
			name: "mutable mount",
			body: `sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
  mount {
    source    = "/cache"
    target    = "/go/pkg/mod"
    read_only = false
  }
}`,
			want: "read_only",
		},
		{
			name: "reserved target",
			body: `sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
  mount {
    source = "/cache"
    target = "/workspace/cache"
  }
}`,
			want: "reserved",
		},
		{
			name: "multiple resources",
			body: `sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
  resources {}
  resources {}
}`,
			want: "at most one",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			writePlannerFile(t, filepath.Join(dir, "workflow.sofa.hcl"), tt.body)
			cfg := newTestPlanner(t, dir, nil)
			initPlanner(t, cfg, dir)
			require.ErrorContains(t, cfg.RunPlan(), tt.want)
		})
	}
}

func TestSandboxRejectsEntrypointAttribute(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
	}{
		{
			name: "non-empty list entrypoint",
			body: `sandbox "go_env" {
  runtime    = "podman"
  image      = "ghcr.io/example/go:1.27"
  entrypoint = ["/bin/sh"]
}`,
		},
		{
			name: "null entrypoint",
			body: `sandbox "go_env" {
  runtime    = "podman"
  image      = "ghcr.io/example/go:1.27"
  entrypoint = null
}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			writePlannerFile(t, filepath.Join(dir, "workflow.sofa.hcl"), tc.body)
			cfg := newTestPlanner(t, dir, nil)
			loaded, diags, err := config.LoadDirectoryContext(context.Background(), dir)
			require.NoError(t, err)
			require.False(t, diags.HasErrors(), diags.Error())
			err = cfg.Init(loaded.Blocks)
			if err == nil {
				err = cfg.RunPlan()
			}
			require.Error(t, err)
			require.Contains(t, err.Error(), "entrypoint")
		})
	}
}

func TestSandboxConfigReturnsDeepCopy(t *testing.T) {
	dir := t.TempDir()
	writePlannerFile(t, filepath.Join(dir, "workflow.sofa.hcl"), `
sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
  mount {
    source = "/cache"
    target = "/go/pkg/mod"
  }
}
`)

	cfg := newTestPlanner(t, dir, nil)
	initPlanner(t, cfg, dir)
	require.NoError(t, cfg.RunPlan())

	var block *sandboxspec.SandboxBlock
	for _, vertex := range cfg.GetVertices() {
		if candidate, ok := vertex.(*sandboxspec.SandboxBlock); ok {
			block = candidate
		}
	}
	require.NotNil(t, block)
	snapshot := block.SandboxConfig()
	snapshot.Mounts[0].Target = "/mutated"
	require.Equal(t, "/go/pkg/mod", block.SandboxConfig().Mounts[0].Target)
}

func TestSandboxPlannerHostResourcesAccepted(t *testing.T) {
	dir := t.TempDir()
	writePlannerFile(t, filepath.Join(dir, "workflow.sofa.hcl"), `
sandbox "host_dev" {
  runtime = "host"

  constraint {
    attribute = "os"
    value     = "darwin"
  }

  resources {
    cpus   = "8"
    memory = "32g"

    device "apple/gpu" {
      count = 2
    }
  }
}

output "runtime" {
  value = sandbox.host_dev.runtime
}
`)

	cfg := newTestPlanner(t, dir, nil)
	initPlanner(t, cfg, dir)
	require.NoError(t, cfg.RunPlan())
	require.Equal(t, "host", cfg.Outputs()[0].Value.AsString())

	var block *sandboxspec.SandboxBlock
	for _, vertex := range cfg.GetVertices() {
		if candidate, ok := vertex.(*sandboxspec.SandboxBlock); ok {
			block = candidate
		}
	}
	require.NotNil(t, block)
	planned := block.SandboxConfig()
	require.Equal(t, []sandboxspec.ConstraintSpec{{Attribute: "os", Operator: "=", Value: "darwin"}}, planned.Constraints)
	require.NotNil(t, planned.Resources)
	require.Equal(t, []sandboxspec.DeviceSpec{{Name: "apple/gpu", Count: 2}}, planned.Resources.Devices)
}

func TestSandboxConfigReturnsDeepCopyOfScheduling(t *testing.T) {
	dir := t.TempDir()
	writePlannerFile(t, filepath.Join(dir, "workflow.sofa.hcl"), `
sandbox "gpu_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"

  constraint {
    attribute = "os"
    value     = "linux"
  }

  affinity {
    attribute = "arch"
    value     = "arm64"
    weight    = 10
  }

  resources {
    cpus = "4"

    device "nvidia/gpu" {
      count = 1

      constraint {
        attribute = "memory"
        operator  = ">="
        value     = "40g"
      }
    }
  }
}
`)

	cfg := newTestPlanner(t, dir, nil)
	initPlanner(t, cfg, dir)
	require.NoError(t, cfg.RunPlan())

	var block *sandboxspec.SandboxBlock
	for _, vertex := range cfg.GetVertices() {
		if candidate, ok := vertex.(*sandboxspec.SandboxBlock); ok {
			block = candidate
		}
	}
	require.NotNil(t, block)

	snapshot := block.SandboxConfig()
	snapshot.Constraints[0].Attribute = "arch"
	snapshot.Affinities[0].Weight = 99
	snapshot.Resources.Devices[0].Name = "gpu"
	snapshot.Resources.Devices[0].Constraints[0].Value = "8g"

	again := block.SandboxConfig()
	require.Equal(t, "os", again.Constraints[0].Attribute)
	require.Equal(t, 10, again.Affinities[0].Weight)
	require.Equal(t, "nvidia/gpu", again.Resources.Devices[0].Name)
	require.Equal(t, "40g", again.Resources.Devices[0].Constraints[0].Value)
}

func TestSandboxPlannerDynamicConstraintBlocks(t *testing.T) {
	dir := t.TempDir()
	writePlannerFile(t, filepath.Join(dir, "workflow.sofa.hcl"), `
sandbox "gpu_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"

  dynamic "constraint" {
    for_each = [{ attribute = "os", value = "linux" }]
    content {
      attribute = constraint.value.attribute
      value     = constraint.value.value
    }
  }

  resources {
    cpus = "4"

    device "nvidia/gpu" {
      count = 2
    }
  }
}
`)

	cfg := newTestPlanner(t, dir, nil)
	initPlanner(t, cfg, dir)
	require.NoError(t, cfg.RunPlan())

	var block *sandboxspec.SandboxBlock
	for _, vertex := range cfg.GetVertices() {
		if candidate, ok := vertex.(*sandboxspec.SandboxBlock); ok {
			block = candidate
		}
	}
	require.NotNil(t, block)

	planned := block.SandboxConfig()
	require.Equal(t, []sandboxspec.ConstraintSpec{{Attribute: "os", Operator: "=", Value: "linux"}}, planned.Constraints)
	require.NotNil(t, planned.Resources)
	require.Equal(t, []sandboxspec.DeviceSpec{{Name: "nvidia/gpu", Count: 2}}, planned.Resources.Devices)
}

func TestSandboxPlannerRejectsDynamicDeviceBlocks(t *testing.T) {
	dir := t.TempDir()
	writePlannerFile(t, filepath.Join(dir, "workflow.sofa.hcl"), `
sandbox "gpu_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"

  resources {
    cpus = "4"

    dynamic "device" {
      for_each = [{ name = "nvidia/gpu", count = 2 }]
      content {
        name  = device.value.name
        count = device.value.count
      }
    }
  }
}
`)

	cfg := newTestPlanner(t, dir, nil)
	loaded, diags, err := config.LoadDirectoryContext(context.Background(), dir)
	require.NoError(t, err)
	require.False(t, diags.HasErrors(), diags.Error())
	err = cfg.Init(loaded.Blocks)
	if err == nil {
		err = cfg.RunPlan()
	}
	require.ErrorContains(t, err, "All device blocks must have 1 labels")
}
