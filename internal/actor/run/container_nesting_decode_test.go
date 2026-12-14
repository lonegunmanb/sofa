package run

import (
	"testing"

	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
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
		"env":             cty.Map(cty.String),
		"env_refs":        cty.Map(cty.String),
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
		"env": cty.MapVal(map[string]cty.Value{
			"HTTP_PROXY": cty.StringVal("http://proxy.internal:8080"),
		}),
		"env_refs": cty.MapVal(map[string]cty.Value{
			"HTTPS_PROXY": cty.StringVal("HOST_HTTPS_PROXY"),
		}),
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
	require.Equal(t, map[string]string{"HTTP_PROXY": "http://proxy.internal:8080"}, cfg.ContainerNesting.Env)
	require.Equal(t, map[string]string{"HTTPS_PROXY": "HOST_HTTPS_PROXY"}, cfg.ContainerNesting.EnvRefs)
	require.NotNil(t, cfg.ContainerNesting.Resources)
	require.Equal(t, "2", cfg.ContainerNesting.Resources.CPUs)
	require.Equal(t, "4g", cfg.ContainerNesting.Resources.Memory)
}

func TestDecodeSandboxFromPlanConfigContainerNestingLegacyWithoutEnvMaps(t *testing.T) {
	fields := plainSandboxPlanValue()
	fields["container_nesting"] = cty.ObjectVal(map[string]cty.Value{
		"runtime":         cty.StringVal("docker"),
		"image":           cty.StringVal("docker:27-dind-rootless"),
		"privileged":      cty.BoolVal(false),
		"startup_timeout": cty.StringVal("1m"),
		"registry_mirror": cty.StringVal("https://mirror.example.com"),
		"resources":       cty.NullVal(testSandboxResourcesType),
	})

	cfg, err := decodeSandboxFromPlanConfig(cty.ObjectVal(fields))
	require.NoError(t, err)
	require.NotNil(t, cfg.ContainerNesting)
	require.Equal(t, "docker", cfg.ContainerNesting.Runtime)
	require.Empty(t, cfg.ContainerNesting.Env)
	require.Empty(t, cfg.ContainerNesting.EnvRefs)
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

func schedulingPlanTypes() (constraintType, affinityType, deviceType, resourcesType cty.Type) {
	constraintType = cty.Object(map[string]cty.Type{
		"attribute": cty.String,
		"operator":  cty.String,
		"value":     cty.String,
	})
	affinityType = cty.Object(map[string]cty.Type{
		"attribute": cty.String,
		"operator":  cty.String,
		"value":     cty.String,
		"weight":    cty.Number,
	})
	deviceType = cty.Object(map[string]cty.Type{
		"name":        cty.String,
		"count":       cty.Number,
		"constraints": cty.List(constraintType),
		"affinities":  cty.List(affinityType),
	})
	resourcesType = cty.Object(map[string]cty.Type{
		"cpus":    cty.String,
		"memory":  cty.String,
		"devices": cty.List(deviceType),
	})
	return constraintType, affinityType, deviceType, resourcesType
}

func TestDecodeSandboxFromPlanConfigScheduling(t *testing.T) {
	constraintType, affinityType, deviceType, resourcesType := schedulingPlanTypes()

	fields := plainSandboxPlanValue()
	fields["constraints"] = cty.ListVal([]cty.Value{
		cty.ObjectVal(map[string]cty.Value{
			"attribute": cty.StringVal("os"),
			"operator":  cty.StringVal("="),
			"value":     cty.StringVal("linux"),
		}),
	})
	fields["affinities"] = cty.ListVal([]cty.Value{
		cty.ObjectVal(map[string]cty.Value{
			"attribute": cty.StringVal("cpu.model"),
			"operator":  cty.StringVal("regexp"),
			"value":     cty.StringVal("EPYC"),
			"weight":    cty.NumberIntVal(40),
		}),
	})
	fields["resources"] = cty.ObjectVal(map[string]cty.Value{
		"cpus":   cty.StringVal("8"),
		"memory": cty.StringVal("32g"),
		"devices": cty.ListVal([]cty.Value{
			cty.ObjectVal(map[string]cty.Value{
				"name":  cty.StringVal("nvidia/gpu"),
				"count": cty.NumberIntVal(2),
				"constraints": cty.ListVal([]cty.Value{
					cty.ObjectVal(map[string]cty.Value{
						"attribute": cty.StringVal("memory"),
						"operator":  cty.StringVal(">="),
						"value":     cty.StringVal("40g"),
					}),
				}),
				"affinities": cty.ListVal([]cty.Value{
					cty.ObjectVal(map[string]cty.Value{
						"attribute": cty.StringVal("model"),
						"operator":  cty.StringVal("="),
						"value":     cty.StringVal("H100"),
						"weight":    cty.NumberIntVal(80),
					}),
				}),
			}),
		}),
	})
	require.Equal(t, cty.List(constraintType), fields["constraints"].Type())
	require.Equal(t, cty.List(affinityType), fields["affinities"].Type())
	require.Equal(t, resourcesType, fields["resources"].Type())
	deviceList := fields["resources"].GetAttr("devices")
	require.Equal(t, cty.List(deviceType), deviceList.Type())

	cfg, err := decodeSandboxFromPlanConfig(cty.ObjectVal(fields))
	require.NoError(t, err)
	require.Equal(t, []sandboxspec.ConstraintSpec{{Attribute: "os", Operator: "=", Value: "linux"}}, cfg.Constraints)
	require.Equal(t, []sandboxspec.AffinitySpec{{Attribute: "cpu.model", Operator: "regexp", Value: "EPYC", Weight: 40}}, cfg.Affinities)
	require.NotNil(t, cfg.Resources)
	require.Equal(t, "8", cfg.Resources.CPUs)
	require.Equal(t, "32g", cfg.Resources.Memory)
	require.Equal(t, []sandboxspec.DeviceSpec{{
		Name:        "nvidia/gpu",
		Count:       2,
		Constraints: []sandboxspec.ConstraintSpec{{Attribute: "memory", Operator: ">=", Value: "40g"}},
		Affinities:  []sandboxspec.AffinitySpec{{Attribute: "model", Operator: "=", Value: "H100", Weight: 80}},
	}}, cfg.Resources.Devices)
}

func TestDecodeSandboxFromPlanConfigLegacyWithoutScheduling(t *testing.T) {
	cfg, err := decodeSandboxFromPlanConfig(cty.ObjectVal(plainSandboxPlanValue()))
	require.NoError(t, err)
	require.Nil(t, cfg.Constraints)
	require.Nil(t, cfg.Affinities)
	require.Nil(t, cfg.Resources)
}

func TestDecodeSandboxFromPlanConfigSchedulingDefaults(t *testing.T) {
	constraintType, affinityType, deviceType, resourcesType := schedulingPlanTypes()

	fields := plainSandboxPlanValue()
	fields["constraints"] = cty.ListVal([]cty.Value{
		cty.ObjectVal(map[string]cty.Value{
			"attribute": cty.StringVal("os"),
			"operator":  cty.NullVal(cty.String),
			"value":     cty.StringVal("linux"),
		}),
	})
	fields["resources"] = cty.ObjectVal(map[string]cty.Value{
		"cpus":   cty.StringVal("4"),
		"memory": cty.StringVal("8g"),
		"devices": cty.ListVal([]cty.Value{
			cty.ObjectVal(map[string]cty.Value{
				"name":        cty.StringVal("gpu"),
				"count":       cty.NullVal(cty.Number),
				"constraints": cty.ListValEmpty(constraintType),
				"affinities":  cty.ListValEmpty(affinityType),
			}),
		}),
	})
	require.Equal(t, cty.List(deviceType), fields["resources"].GetAttr("devices").Type())
	require.Equal(t, resourcesType, fields["resources"].Type())

	cfg, err := decodeSandboxFromPlanConfig(cty.ObjectVal(fields))
	require.NoError(t, err)
	require.Equal(t, []sandboxspec.ConstraintSpec{{Attribute: "os", Operator: "=", Value: "linux"}}, cfg.Constraints)
	require.Equal(t, []sandboxspec.DeviceSpec{{Name: "gpu", Count: 1}}, cfg.Resources.Devices)
}
