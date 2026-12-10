package spec

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSandboxBlockKataDriverDecode(t *testing.T) {
	tests := []struct {
		name       string
		driverLine string
		wantStored string
		wantEff    string
	}{
		{name: "omitted defaults to nerdctl", driverLine: "", wantStored: "", wantEff: KataNerdctlDriver},
		{name: "explicit nerdctl", driverLine: `  driver  = "nerdctl"` + "\n", wantStored: "nerdctl", wantEff: "nerdctl"},
		{name: "explicit docker", driverLine: `  driver  = "docker"` + "\n", wantStored: "docker", wantEff: "docker"},
		{name: "mixed case and padding normalize", driverLine: `  driver  = "  Docker "` + "\n", wantStored: "docker", wantEff: "docker"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			block, err := decodeSandboxBlock(t, fmt.Sprintf(`sandbox "vm" {
  runtime = "katacontainer"
  image   = "ghcr.io/example/go:1.27"
%s}`, tt.driverLine))
			require.NoError(t, err)

			cfg := block.SandboxConfig()
			assert.Equal(t, tt.wantStored, cfg.Driver)
			assert.Equal(t, tt.wantEff, cfg.EffectiveKataDriver())
		})
	}
}

func TestSandboxBlockDriverRejections(t *testing.T) {
	tests := []struct {
		name string
		src  string
		want string
	}{
		{
			name: "kata unknown driver",
			src: `sandbox "vm" {
  runtime = "katacontainer"
  image   = "ghcr.io/example/go:1.27"
  driver  = "podman"
}`,
			want: `sandbox driver must be "nerdctl" or "docker" for runtime = "katacontainer" (got "podman")`,
		},
		{
			name: "podman with driver",
			src: `sandbox "go" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
  driver  = "docker"
}`,
			want: `sandbox attribute driver is only supported when runtime = "katacontainer" (got runtime = "podman")`,
		},
		{
			name: "docker with driver",
			src: `sandbox "go" {
  runtime = "docker"
  image   = "ghcr.io/example/go:1.27"
  driver  = "nerdctl"
}`,
			want: `sandbox attribute driver is only supported when runtime = "katacontainer" (got runtime = "docker")`,
		},
		{
			name: "nerdctl with driver",
			src: `sandbox "go" {
  runtime = "nerdctl"
  image   = "ghcr.io/example/go:1.27"
  driver  = "nerdctl"
}`,
			want: `sandbox attribute driver is only supported when runtime = "katacontainer" (got runtime = "nerdctl")`,
		},
		{
			name: "host with driver",
			src: `sandbox "dev" {
  runtime = "host"
  driver  = "docker"
}`,
			want: `sandbox attribute driver is only supported when runtime = "katacontainer" (got runtime = "host")`,
		},
		{
			name: "blank kata driver is accepted as the default",
			src: `sandbox "vm" {
  runtime = "katacontainer"
  image   = "ghcr.io/example/go:1.27"
  driver  = "   "
}`,
			want: "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			block, err := decodeSandboxBlock(t, tt.src)
			if tt.want == "" {
				require.NoError(t, err)
				assert.Empty(t, block.SandboxConfig().Driver)
				assert.Equal(t, KataNerdctlDriver, block.SandboxConfig().EffectiveKataDriver())
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.want)
		})
	}
}

func TestSandboxConfigValidateDriver(t *testing.T) {
	t.Parallel()

	kata := SandboxConfig{Runtime: KataRuntime, Image: "ghcr.io/example/go:1.27", Network: "bridge"}
	for _, driver := range []string{"", "nerdctl", "docker", " Docker ", "NERDCTL"} {
		cfg := cloneSandboxConfig(kata)
		cfg.Driver = driver
		require.NoError(t, cfg.Validate(), driver)
	}

	invalid := cloneSandboxConfig(kata)
	invalid.Driver = "containerd"
	err := invalid.Validate()
	require.Error(t, err)
	assert.Contains(t, err.Error(), `sandbox driver must be "nerdctl" or "docker" for runtime = "katacontainer" (got "containerd")`)

	nonKata := SandboxConfig{Runtime: PodmanRuntime, Image: "ghcr.io/example/go:1.27", Network: "none"}
	nonKata.Driver = "docker"
	err = nonKata.Validate()
	require.Error(t, err)
	assert.Contains(t, err.Error(), `sandbox attribute driver is only supported when runtime = "katacontainer" (got runtime = "podman")`)
}

func TestSandboxConfigEffectiveKataDriver(t *testing.T) {
	t.Parallel()

	assert.Equal(t, "", SandboxConfig{Runtime: PodmanRuntime, Driver: "docker"}.EffectiveKataDriver())
	assert.Equal(t, KataNerdctlDriver, SandboxConfig{Runtime: KataRuntime}.EffectiveKataDriver())
	assert.Equal(t, KataDockerDriver, SandboxConfig{Runtime: KataRuntime, Driver: "Docker"}.EffectiveKataDriver())
}

func TestSandboxBlockDriverUnplannedConfig(t *testing.T) {
	t.Parallel()

	block := &SandboxBlock{
		Runtime: KataRuntime,
		Image:   ptrString("ghcr.io/example/go:1.27"),
		Driver:  ptrString("Docker"),
	}
	cfg := block.SandboxConfig()
	assert.Equal(t, "docker", cfg.Driver)
	assert.Equal(t, "docker", cfg.EffectiveKataDriver())
}

func TestSandboxBlockDriverConstraintAttributeAllowed(t *testing.T) {
	t.Parallel()

	for _, attr := range []string{AttrKataDriver, AttrRuntime, AttrCPUNestedVirt} {
		require.NoError(t, validateConstraintAttribute("constraint", "node", attr), attr)
	}
}
