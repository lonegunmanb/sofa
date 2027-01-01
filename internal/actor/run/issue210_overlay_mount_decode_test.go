package run

import (
	"testing"

	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
)

func TestIssue210DecodeSandboxFromPlanConfigPreservesMountOverlay(t *testing.T) {
	t.Run("overlay mount survives plan decode and validates", func(t *testing.T) {
		fields := plainSandboxPlanValue()
		fields["mounts"] = cty.ListVal([]cty.Value{
			cty.ObjectVal(map[string]cty.Value{
				"source":    cty.StringVal("/tmp/go-mod-cache"),
				"target":    cty.StringVal("/go/pkg/mod"),
				"read_only": cty.BoolVal(false),
				"overlay":   cty.BoolVal(true),
			}),
			cty.ObjectVal(map[string]cty.Value{
				"source":    cty.StringVal("/tmp/toolchain"),
				"target":    cty.StringVal("/opt/toolchain"),
				"read_only": cty.BoolVal(true),
				"overlay":   cty.BoolVal(false),
			}),
		})

		cfg, err := decodeSandboxFromPlanConfig(cty.ObjectVal(fields))
		require.NoError(t, err)
		require.Equal(t, []sandboxspec.MountSpec{
			{Source: "/tmp/go-mod-cache", Target: "/go/pkg/mod", ReadOnly: false, Overlay: true},
			{Source: "/tmp/toolchain", Target: "/opt/toolchain", ReadOnly: true, Overlay: false},
		}, cfg.Mounts)
		require.NoError(t, cfg.Validate())
	})

	t.Run("legacy mount without overlay attribute stays read-only", func(t *testing.T) {
		fields := plainSandboxPlanValue()
		fields["mounts"] = cty.ListVal([]cty.Value{
			cty.ObjectVal(map[string]cty.Value{
				"source":    cty.StringVal("/tmp/toolchain"),
				"target":    cty.StringVal("/opt/toolchain"),
				"read_only": cty.BoolVal(true),
			}),
		})

		cfg, err := decodeSandboxFromPlanConfig(cty.ObjectVal(fields))
		require.NoError(t, err)
		require.Len(t, cfg.Mounts, 1)
		require.True(t, cfg.Mounts[0].ReadOnly)
		require.False(t, cfg.Mounts[0].Overlay)
		require.NoError(t, cfg.Validate())
	})

	t.Run("read_write and invalid overlay combinations remain rejected", func(t *testing.T) {
		fields := plainSandboxPlanValue()
		fields["mounts"] = cty.ListVal([]cty.Value{
			cty.ObjectVal(map[string]cty.Value{
				"source":    cty.StringVal("/tmp/cache"),
				"target":    cty.StringVal("/go/pkg/mod"),
				"read_only": cty.BoolVal(true),
				"overlay":   cty.BoolVal(true),
			}),
		})
		cfg, err := decodeSandboxFromPlanConfig(cty.ObjectVal(fields))
		require.NoError(t, err)
		require.ErrorContains(t, cfg.Validate(), "cannot combine overlay = true with read_only = true")

		fields["mounts"] = cty.ListVal([]cty.Value{
			cty.ObjectVal(map[string]cty.Value{
				"source":    cty.StringVal("/tmp/cache"),
				"target":    cty.StringVal("/go/pkg/mod"),
				"read_only": cty.BoolVal(false),
				"overlay":   cty.BoolVal(false),
			}),
		})
		cfg, err = decodeSandboxFromPlanConfig(cty.ObjectVal(fields))
		require.NoError(t, err)
		require.ErrorContains(t, cfg.Validate(), "must set read_only = true")
	})
}
