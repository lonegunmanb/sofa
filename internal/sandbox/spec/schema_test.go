package spec

import (
	"testing"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/hashicorp/hcl/v2/hclwrite"
	"github.com/lonegunmanb/golden"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
)

func TestSandboxConfigValidate(t *testing.T) {
	valid := SandboxConfig{
		Runtime: "podman",
		Image:   "ghcr.io/example/go:1.27",
		Network: "none",
		Mounts: []MountSpec{{
			Source:   "/cache",
			Target:   "/go/pkg/mod",
			ReadOnly: true,
		}},
		Resources: &ResourcesSpec{CPUs: "0.5", Memory: "2g"},
	}
	require.NoError(t, valid.Validate())

	for _, network := range []string{"bridge", "none", "host"} {
		cfg := cloneSandboxConfig(valid)
		cfg.Network = network
		require.NoError(t, cfg.Validate())
	}

	tests := []struct {
		name   string
		mutate func(*SandboxConfig)
		want   string
	}{
		{"runtime", func(c *SandboxConfig) { c.Runtime = "qemu" }, "runtime"},
		{"image whitespace", func(c *SandboxConfig) { c.Image = "bad image" }, "whitespace"},
		{"network", func(c *SandboxConfig) { c.Network = "private" }, "network"},
		{"relative target", func(c *SandboxConfig) { c.Mounts[0].Target = "cache" }, "absolute"},
		{"root target", func(c *SandboxConfig) { c.Mounts[0].Target = "/" }, "root"},
		{"workspace target", func(c *SandboxConfig) { c.Mounts[0].Target = "/workspace/cache" }, "reserved"},
		{"sofa target", func(c *SandboxConfig) { c.Mounts[0].Target = "/.sofa/cache" }, "reserved"},
		{
			"duplicate target",
			func(c *SandboxConfig) {
				c.Mounts = append(c.Mounts, MountSpec{Source: "/other", Target: "/go/pkg/mod/", ReadOnly: true})
			},
			"duplicate",
		},
		{"mutable mount", func(c *SandboxConfig) { c.Mounts[0].ReadOnly = false }, "read_only"},
		{"bad cpu", func(c *SandboxConfig) { c.Resources.CPUs = "0" }, "cpus"},
		{"infinite cpu", func(c *SandboxConfig) { c.Resources.CPUs = "+Inf" }, "cpus"},
		{"bad memory", func(c *SandboxConfig) { c.Resources.Memory = "2x" }, "memory"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := cloneSandboxConfig(valid)
			tt.mutate(&cfg)
			require.ErrorContains(t, cfg.Validate(), tt.want)
		})
	}
}

func TestSandboxBlockDefaultsNetworkToBridge(t *testing.T) {
	block := &SandboxBlock{
		Runtime: "podman",
		Image:   ptrString("ghcr.io/example/go:1.27"),
	}
	require.Equal(t, "bridge", block.SandboxConfig().Network)
	require.Equal(t, "ghcr.io/example/go:1.27", block.SandboxConfig().Image)
}

func ptrString(value string) *string { return &value }

func decodeSandboxBlock(t *testing.T, src string) (*SandboxBlock, error) {
	t.Helper()
	sf, sDiags := hclsyntax.ParseConfig([]byte(src), "sandbox.sofa.hcl", hcl.InitialPos)
	require.False(t, sDiags.HasErrors(), sDiags.Error())
	wf, wDiags := hclwrite.ParseConfig([]byte(src), "sandbox.sofa.hcl", hcl.InitialPos)
	require.False(t, wDiags.HasErrors(), wDiags.Error())

	sb := sf.Body.(*hclsyntax.Body).Blocks[0]
	wrapped := &hclsyntax.Block{
		Type:            sb.Type,
		Labels:          append([]string{""}, sb.Labels...),
		Body:            sb.Body,
		TypeRange:       sb.TypeRange,
		LabelRanges:     sb.LabelRanges,
		OpenBraceRange:  sb.OpenBraceRange,
		CloseBraceRange: sb.CloseBraceRange,
	}
	hb := golden.NewHclBlock(wrapped, wf.Body().Blocks()[0], nil)
	golden.RegisterBlock(&SandboxBlock{})
	base := golden.NewBasicConfig(t.TempDir(), "sofa", "sofa", nil, nil, nil)
	block := &SandboxBlock{BaseBlock: golden.NewBaseBlock(base, hb)}
	if err := golden.Decode(block); err != nil {
		return block, err
	}
	return block, block.ExecuteDuringPlan()
}

func TestSandboxBlockHostRuntimeSchema(t *testing.T) {
	accepted := map[string]string{
		"omits image and network": `sandbox "host_dev" {
  runtime = "host"
}`,
		"explicit host network": `sandbox "host_dev" {
  runtime = "host"
  network = "host"
}`,
	}
	for name, src := range accepted {
		t.Run(name, func(t *testing.T) {
			block, err := decodeSandboxBlock(t, src)
			require.NoError(t, err)
			cfg := block.SandboxConfig()
			require.Equal(t, "host", cfg.Runtime)
			require.Equal(t, "host", cfg.Network)
			require.Empty(t, cfg.Image)

			// Value() MUST keep a stable object shape with an empty image for host sandboxes.
			value := block.Value()
			require.Equal(t, cty.String, value.GetAttr("image").Type())
			require.Equal(t, "", value.GetAttr("image").AsString())
			require.Equal(t, "host", value.GetAttr("network").AsString())
			require.Equal(t, "host", value.GetAttr("runtime").AsString())
		})
	}

	rejected := map[string]struct {
		src  string
		want string
	}{
		"empty image attribute": {
			src: `sandbox "host_dev" {
  runtime = "host"
  image   = ""
}`,
			want: `sandbox with runtime "host" must not set image`,
		},
		"non-empty image attribute": {
			src: `sandbox "host_dev" {
  runtime = "host"
  image   = "alpine:latest"
}`,
			want: `sandbox with runtime "host" must not set image`,
		},
		"mount block": {
			src: `sandbox "host_dev" {
  runtime = "host"

  mount {
    source    = "/var/cache"
    target    = "/go/pkg/mod"
    read_only = true
  }
}`,
			want: `sandbox with runtime "host" must not declare mount blocks`,
		},
		"resources block": {
			src: `sandbox "host_dev" {
  runtime = "host"

  resources {
    cpus   = "2"
    memory = "4g"
  }
}`,
			want: `sandbox with runtime "host" must not declare resources`,
		},
		"bridge network": {
			src: `sandbox "host_dev" {
  runtime = "host"
  network = "bridge"
}`,
			want: `sandbox with runtime "host" only supports network = "host"`,
		},
		"none network": {
			src: `sandbox "host_dev" {
  runtime = "host"
  network = "none"
}`,
			want: `sandbox with runtime "host" only supports network = "host"`,
		},
	}
	for name, tt := range rejected {
		t.Run(name, func(t *testing.T) {
			_, err := decodeSandboxBlock(t, tt.src)
			require.ErrorContains(t, err, tt.want)
		})
	}
}

func TestSandboxBlockHostAcceptsNullImage(t *testing.T) {
	block, err := decodeSandboxBlock(t, `sandbox "host_dev" {
  runtime = "host"
  image   = null
}`)
	require.NoError(t, err)
	require.Nil(t, block.Image)
	cfg := block.SandboxConfig()
	require.Empty(t, cfg.Image)
	require.Equal(t, "host", cfg.Network)
	require.Equal(t, "", block.Value().GetAttr("image").AsString())
}

func TestSandboxBlockHostValidationOrder(t *testing.T) {
	tests := []struct {
		name string
		src  string
		want string
	}{
		{
			name: "image reported before multiple resources",
			src: `sandbox "host_dev" {
  runtime = "host"
  image   = "alpine:latest"

  resources {
    cpus = "2"
  }

  resources {
    cpus = "4"
  }
}`,
			want: `sandbox with runtime "host" must not set image`,
		},
		{
			name: "multiple resources reported as host resources exclusion",
			src: `sandbox "host_dev" {
  runtime = "host"

  resources {
    cpus = "2"
  }

  resources {
    cpus = "4"
  }
}`,
			want: `sandbox with runtime "host" must not declare resources`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := decodeSandboxBlock(t, tt.src)
			require.ErrorContains(t, err, tt.want)
			require.NotContains(t, err.Error(), "at most one resources block")
		})
	}

	_, err := decodeSandboxBlock(t, `sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"

  resources {
    cpus = "2"
  }

  resources {
    cpus = "4"
  }
}`)
	require.ErrorContains(t, err, "sandbox must have at most one resources block")
}

func TestSandboxBlockContainerRuntimeStillRequiresImage(t *testing.T) {
	_, err := decodeSandboxBlock(t, `sandbox "go_env" {
  runtime = "podman"
}`)
	require.ErrorContains(t, err, "sandbox image is required")

	block, err := decodeSandboxBlock(t, `sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}`)
	require.NoError(t, err)
	require.Equal(t, "bridge", block.SandboxConfig().Network)
	require.Equal(t, "ghcr.io/example/go:1.27", block.Value().GetAttr("image").AsString())
}

func TestSandboxBlockRejectsEntrypointViaGoldenDecode(t *testing.T) {
	for _, src := range []string{
		`sandbox "go_env" {
  runtime    = "podman"
  image      = "ghcr.io/example/go:1.27"
  entrypoint = ["/bin/sh"]
}`,
		`sandbox "go_env" {
  runtime    = "podman"
  image      = "ghcr.io/example/go:1.27"
  entrypoint = null
}`,
	} {
		sf, sDiags := hclsyntax.ParseConfig([]byte(src), "sandbox.sofa.hcl", hcl.InitialPos)
		require.False(t, sDiags.HasErrors(), sDiags.Error())
		wf, wDiags := hclwrite.ParseConfig([]byte(src), "sandbox.sofa.hcl", hcl.InitialPos)
		require.False(t, wDiags.HasErrors(), wDiags.Error())

		sb := sf.Body.(*hclsyntax.Body).Blocks[0]
		wrapped := &hclsyntax.Block{
			Type:            sb.Type,
			Labels:          append([]string{""}, sb.Labels...),
			Body:            sb.Body,
			TypeRange:       sb.TypeRange,
			LabelRanges:     sb.LabelRanges,
			OpenBraceRange:  sb.OpenBraceRange,
			CloseBraceRange: sb.CloseBraceRange,
		}
		hb := golden.NewHclBlock(wrapped, wf.Body().Blocks()[0], nil)
		golden.RegisterBlock(&SandboxBlock{})
		base := golden.NewBasicConfig(t.TempDir(), "sofa", "sofa", nil, nil, nil)
		block := &SandboxBlock{BaseBlock: golden.NewBaseBlock(base, hb)}
		err := golden.Decode(block)
		require.Error(t, err)
		require.Contains(t, err.Error(), "entrypoint")
	}
}
