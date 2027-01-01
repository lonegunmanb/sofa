package server

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
)

func TestIssue210DecodeSandboxNodeConfigPreservesMountOverlay(t *testing.T) {
	t.Parallel()

	t.Run("overlay mount survives the plan projection", func(t *testing.T) {
		t.Parallel()

		cfg, ok := decodeSandboxNodeConfig(cty.ObjectVal(map[string]cty.Value{
			"runtime": cty.StringVal("podman"),
			"image":   cty.StringVal("ghcr.io/example/go:1.27"),
			"network": cty.StringVal("bridge"),
			"mounts": cty.ListVal([]cty.Value{
				cty.ObjectVal(map[string]cty.Value{
					"source":    cty.StringVal("/tmp/go-mod-cache"),
					"target":    cty.StringVal("/go/pkg/mod"),
					"read_only": cty.BoolVal(false),
					"overlay":   cty.BoolVal(true),
				}),
			}),
		}))
		require.True(t, ok)
		require.Len(t, cfg.Mounts, 1)
		assert.True(t, cfg.Mounts[0].Overlay)
		assert.False(t, cfg.Mounts[0].ReadOnly)
		assert.Equal(t, "/tmp/go-mod-cache", cfg.Mounts[0].Source)
		assert.Equal(t, "/go/pkg/mod", cfg.Mounts[0].Target)
	})

	t.Run("a legacy mount without overlay decodes read-only", func(t *testing.T) {
		t.Parallel()

		cfg, ok := decodeSandboxNodeConfig(cty.ObjectVal(map[string]cty.Value{
			"runtime": cty.StringVal("podman"),
			"image":   cty.StringVal("ghcr.io/example/go:1.27"),
			"network": cty.StringVal("bridge"),
			"mounts": cty.ListVal([]cty.Value{
				cty.ObjectVal(map[string]cty.Value{
					"source":    cty.StringVal("/tmp/toolchain"),
					"target":    cty.StringVal("/opt/toolchain"),
					"read_only": cty.BoolVal(true),
				}),
			}),
		}))
		require.True(t, ok)
		require.Len(t, cfg.Mounts, 1)
		assert.True(t, cfg.Mounts[0].ReadOnly)
		assert.False(t, cfg.Mounts[0].Overlay)
	})
}
