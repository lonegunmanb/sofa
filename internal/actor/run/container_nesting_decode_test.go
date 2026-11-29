package run

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
)

var (
	testSandboxMountListType = cty.List(cty.Object(map[string]cty.Type{
		"source": cty.String, "target": cty.String, "read_only": cty.Bool,
	}))
	testSandboxResourcesType = cty.Object(map[string]cty.Type{"cpus": cty.String, "memory": cty.String})
	testContainerNestingType = cty.Object(map[string]cty.Type{
		"runtime":         cty.String,
		"image":           cty.String,
		"privileged":      cty.Bool,
		"startup_timeout": cty.String,
		"registry_mirror": cty.String,
		"resources":       testSandboxResourcesType,
	})
)

func plainSandboxPlanValue() map[string]cty.Value {
	return map[string]cty.Value{
		"runtime":   cty.StringVal("podman"),
		"image":     cty.StringVal("ghcr.io/example/go:1.27"),
		"network":   cty.StringVal("none"),
		"mounts":    cty.ListValEmpty(testSandboxMountListType.ElementType()),
		"resources": cty.NullVal(testSandboxResourcesType),
	}
}

func TestDecodeSandboxFromPlanConfigContainerNesting(t *testing.T) {
	fields := plainSandboxPlanValue()
	fields["container_nesting"] = cty.ObjectVal(map[string]cty.Value{
		"runtime":         cty.StringVal("docker"),
		"image":           cty.StringVal("docker:27-dind-rootless"),
		"privileged":      cty.BoolVal(false),
		"startup_timeout": cty.StringVal("1m"),
		"registry_mirror": cty.StringVal("https://mirror.example.com"),
		"resources": cty.ObjectVal(map[string]cty.Value{
			"cpus":   cty.StringVal("2"),
			"memory": cty.StringVal("4g"),
		}),
	})

	cfg, err := decodeSandboxFromPlanConfig(cty.ObjectVal(fields))
	require.NoError(t, err)
	require.NotNil(t, cfg.ContainerNesting)
	require.Equal(t, "docker", cfg.ContainerNesting.Runtime)
	require.Equal(t, "docker:27-dind-rootless", cfg.ContainerNesting.Image)
	require.False(t, cfg.ContainerNesting.Privileged)
	require.Equal(t, "1m", cfg.ContainerNesting.StartupTimeout)
	require.Equal(t, "https://mirror.example.com", cfg.ContainerNesting.RegistryMirror)
	require.NotNil(t, cfg.ContainerNesting.Resources)
	require.Equal(t, "2", cfg.ContainerNesting.Resources.CPUs)
	require.Equal(t, "4g", cfg.ContainerNesting.Resources.Memory)
}

func TestDecodeSandboxFromPlanConfigContainerNestingNullStaysNil(t *testing.T) {
	fields := plainSandboxPlanValue()
	fields["container_nesting"] = cty.NullVal(testContainerNestingType)

	cfg, err := decodeSandboxFromPlanConfig(cty.ObjectVal(fields))
	require.NoError(t, err)
	require.Nil(t, cfg.ContainerNesting)
}

// TestDecodeSandboxFromPlanConfigWithoutContainerNestingAttributeKeepsLegacyPlansReadable
// guards plans written before slice 042 existed: the attribute is simply absent.
func TestDecodeSandboxFromPlanConfigWithoutContainerNestingAttributeKeepsLegacyPlansReadable(t *testing.T) {
	cfg, err := decodeSandboxFromPlanConfig(cty.ObjectVal(plainSandboxPlanValue()))
	require.NoError(t, err)
	require.Nil(t, cfg.ContainerNesting)
	require.Equal(t, "podman", cfg.Runtime)
	require.Equal(t, "ghcr.io/example/go:1.27", cfg.Image)
}
