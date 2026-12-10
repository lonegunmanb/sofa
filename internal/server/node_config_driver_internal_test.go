package server

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
)

// TestDecodeSandboxNodeConfigPreservesKataDriver pins Issue #48: the planned sandbox projection must
// round-trip the optional `driver` attribute so a paused run reconstructs the original CLI.
func TestDecodeSandboxNodeConfigPreservesKataDriver(t *testing.T) {
	t.Parallel()

	t.Run("docker driver survives the plan projection", func(t *testing.T) {
		t.Parallel()

		cfg, ok := decodeSandboxNodeConfig(cty.ObjectVal(map[string]cty.Value{
			"runtime": cty.StringVal("katacontainer"),
			"image":   cty.StringVal("ghcr.io/example/base:1"),
			"network": cty.StringVal("bridge"),
			"driver":  cty.StringVal("docker"),
		}))
		require.True(t, ok)
		assert.Equal(t, "docker", cfg.Driver)
		assert.Equal(t, "katacontainer", cfg.Runtime)
	})

	t.Run("an older plan without driver decodes to the empty default", func(t *testing.T) {
		t.Parallel()

		cfg, ok := decodeSandboxNodeConfig(cty.ObjectVal(map[string]cty.Value{
			"runtime": cty.StringVal("katacontainer"),
			"image":   cty.StringVal("ghcr.io/example/base:1"),
			"network": cty.StringVal("bridge"),
		}))
		require.True(t, ok)
		assert.Empty(t, cfg.Driver)
		assert.Equal(t, "nerdctl", cfg.EffectiveKataDriver())
	})
}
