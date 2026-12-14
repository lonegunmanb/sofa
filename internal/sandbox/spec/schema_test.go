package spec

import (
	"fmt"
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
			name: "multiple resources reported as duplicate resources",
			src: `sandbox "host_dev" {
  runtime = "host"

  resources {
    cpus = "2"
  }

  resources {
    cpus = "4"
  }
}`,
			want: `sandbox must have at most one resources block`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := decodeSandboxBlock(t, tt.src)
			require.ErrorContains(t, err, tt.want)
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

func TestSandboxBlockContainerNestingDefaults(t *testing.T) {
	tests := []struct {
		name         string
		outerRuntime string
		wantRuntime  string
		wantImage    string
	}{
		{name: "podman defaults to podman nesting", outerRuntime: "podman", wantRuntime: "podman", wantImage: DefaultNestedPodmanImage},
		{name: "nerdctl defaults to podman nesting", outerRuntime: "nerdctl", wantRuntime: "podman", wantImage: DefaultNestedPodmanImage},
		{name: "docker defaults to docker nesting", outerRuntime: "docker", wantRuntime: "docker", wantImage: DefaultNestedDockerImage},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			block, err := decodeSandboxBlock(t, fmt.Sprintf(`sandbox "go_env" {
  runtime = %q
  image   = "ghcr.io/example/go:1.27"

  container_nesting {}
}`, tt.outerRuntime))
			require.NoError(t, err)

			cfg := block.SandboxConfig()
			require.NotNil(t, cfg.ContainerNesting)
			require.Equal(t, tt.wantRuntime, cfg.ContainerNesting.Runtime)
			require.Equal(t, tt.wantImage, cfg.ContainerNesting.Image)
			require.True(t, cfg.ContainerNesting.Privileged)
			require.Equal(t, DefaultNestingStartupTimeout, cfg.ContainerNesting.StartupTimeout)
			require.Empty(t, cfg.ContainerNesting.RegistryMirror)
			require.Nil(t, cfg.ContainerNesting.Resources)
		})
	}
}

func TestSandboxBlockContainerNestingExplicitOverrides(t *testing.T) {
	block, err := decodeSandboxBlock(t, `sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"

  container_nesting {
    runtime         = "docker"
    image           = "docker:27-dind-rootless-custom"
    privileged      = false
    startup_timeout = "1m"
    registry_mirror = "https://mirror.example.com"

    resources {
      cpus   = "2"
      memory = "4g"
    }
  }
}`)
	require.NoError(t, err)

	cfg := block.SandboxConfig()
	require.NotNil(t, cfg.ContainerNesting)
	require.Equal(t, "docker", cfg.ContainerNesting.Runtime)
	require.Equal(t, "docker:27-dind-rootless-custom", cfg.ContainerNesting.Image)
	require.False(t, cfg.ContainerNesting.Privileged)
	require.Equal(t, "1m", cfg.ContainerNesting.StartupTimeout)
	require.Equal(t, "https://mirror.example.com", cfg.ContainerNesting.RegistryMirror)
	require.NotNil(t, cfg.ContainerNesting.Resources)
	require.Equal(t, "2", cfg.ContainerNesting.Resources.CPUs)
	require.Equal(t, "4g", cfg.ContainerNesting.Resources.Memory)
}

func TestSandboxBlockContainerNestingEnvAndEnvRefs(t *testing.T) {
	block, err := decodeSandboxBlock(t, `sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"

  container_nesting {
    env = {
      HTTP_PROXY   = "http://proxy.internal:8080"
      NO_PROXY     = "localhost,127.0.0.1"
      VALUE_SPACES = "value with spaces"
    }

    env_refs = {
      HTTPS_PROXY = "HOST_HTTPS_PROXY"
      ALL_PROXY   = "HOST_ALL_PROXY"
    }
  }
}`)
	require.NoError(t, err)

	cfg := block.SandboxConfig()
	require.NotNil(t, cfg.ContainerNesting)
	require.Equal(t, map[string]string{
		"HTTP_PROXY":   "http://proxy.internal:8080",
		"NO_PROXY":     "localhost,127.0.0.1",
		"VALUE_SPACES": "value with spaces",
	}, cfg.ContainerNesting.Env)
	require.Equal(t, map[string]string{
		"HTTPS_PROXY": "HOST_HTTPS_PROXY",
		"ALL_PROXY":   "HOST_ALL_PROXY",
	}, cfg.ContainerNesting.EnvRefs)
	require.Len(t, block.Value().Type().AttributeTypes(), 6,
		"container_nesting env must not change sandbox.<name>.Value()'s six-attribute shape")
}

func TestSandboxBlockContainerNestingEnvOmittedCompatibility(t *testing.T) {
	block, err := decodeSandboxBlock(t, `sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"

  container_nesting {}
}`)
	require.NoError(t, err)
	require.Empty(t, block.SandboxConfig().ContainerNesting.Env)
	require.Empty(t, block.SandboxConfig().ContainerNesting.EnvRefs)
}

func TestSandboxBlockContainerNestingEnvRejections(t *testing.T) {
	tests := []struct {
		name string
		body string
		want string
	}{
		{
			name: "invalid env key",
			body: `env = { "1BAD" = "value" }`,
			want: `sandbox container_nesting env key "1BAD" is not a valid environment variable name`,
		},
		{
			name: "empty env key",
			body: `env = { "" = "value" }`,
			want: `sandbox container_nesting env key "" is not a valid environment variable name`,
		},
		{
			name: "whitespace env key",
			body: `env = { " BAD" = "value" }`,
			want: `sandbox container_nesting env key " BAD" is not a valid environment variable name`,
		},
		{
			name: "empty env value",
			body: `env = { HTTP_PROXY = "" }`,
			want: `sandbox container_nesting env value for key "HTTP_PROXY" must not be empty`,
		},
		{
			name: "whitespace env value",
			body: `env = { HTTP_PROXY = "   " }`,
			want: `sandbox container_nesting env value for key "HTTP_PROXY" must not be empty`,
		},
		{
			name: "newline env value",
			body: `env = { HTTP_PROXY = "http://proxy\ninjected" }`,
			want: `sandbox container_nesting env value for key "HTTP_PROXY" must not contain newlines or NUL bytes`,
		},
		{
			name: "non-string env value",
			body: `env = { HTTP_PROXY = 123 }`,
			want: `sandbox container_nesting env value for "HTTP_PROXY" must be a string`,
		},
		{
			name: "null env value",
			body: `env = { HTTP_PROXY = null }`,
			want: `sandbox container_nesting env value for "HTTP_PROXY" must not be null`,
		},
		{
			name: "invalid env_refs key",
			body: `env_refs = { "1BAD" = "HOST_PROXY" }`,
			want: `sandbox container_nesting env_refs key "1BAD" is not a valid environment variable name`,
		},
		{
			name: "empty env_refs value",
			body: `env_refs = { HTTPS_PROXY = "" }`,
			want: `sandbox container_nesting env_refs value for key "HTTPS_PROXY" must not be empty`,
		},
		{
			name: "whitespace env_refs value",
			body: `env_refs = { HTTPS_PROXY = "   " }`,
			want: `sandbox container_nesting env_refs value for key "HTTPS_PROXY" must not be empty`,
		},
		{
			name: "invalid env_refs value",
			body: `env_refs = { HTTPS_PROXY = "HOST-PROXY" }`,
			want: `sandbox container_nesting env_refs value "HOST-PROXY" for key "HTTPS_PROXY" is not a valid environment variable name`,
		},
		{
			name: "non-string env_refs value",
			body: `env_refs = { HTTPS_PROXY = 123 }`,
			want: `sandbox container_nesting env_refs value for "HTTPS_PROXY" must be a string`,
		},
		{
			name: "overlapping env and env_refs key",
			body: `env = { HTTP_PROXY = "http://proxy.internal:8080" }
    env_refs = { HTTP_PROXY = "HOST_HTTP_PROXY" }`,
			want: `sandbox container_nesting env and env_refs must not both set "HTTP_PROXY"`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := decodeSandboxBlock(t, fmt.Sprintf(`sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"

  container_nesting {
    %s
  }
}`, tt.body))
			require.Error(t, err)
			require.Contains(t, err.Error(), tt.want)
		})
	}
}

func TestSandboxBlockContainerNestingAbsent(t *testing.T) {
	block, err := decodeSandboxBlock(t, `sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}`)
	require.NoError(t, err)
	require.Nil(t, block.SandboxConfig().ContainerNesting)
}

func TestSandboxBlockContainerNestingKeepsValueShape(t *testing.T) {
	block, err := decodeSandboxBlock(t, `sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"

  container_nesting {}
}`)
	require.NoError(t, err)
	require.Equal(t, map[string]cty.Type{
		"address": cty.String,
		"kind":    cty.String,
		"name":    cty.String,
		"runtime": cty.String,
		"image":   cty.String,
		"network": cty.String,
	}, block.Value().Type().AttributeTypes())
}

func TestSandboxBlockContainerNestingRejections(t *testing.T) {
	tests := []struct {
		name string
		src  string
		want string
	}{
		{
			name: "duplicate nesting blocks",
			src: `sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"

  container_nesting {}

  container_nesting {}
}`,
			want: "sandbox must have at most one container_nesting block",
		},
		{
			name: "duplicate nested resources blocks",
			src: `sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"

  container_nesting {
    resources {
      cpus = "1"
    }

    resources {
      cpus = "2"
    }
  }
}`,
			want: "sandbox container_nesting must have at most one resources block",
		},
		{
			name: "outer kirk runtime",
			src: `sandbox "go_env" {
  runtime = "kirk"
  image   = "ghcr.io/example/go:1.27"

  container_nesting {}
}`,
			want: `sandbox container_nesting is only supported with runtime podman, docker, nerdctl, or katacontainer (got "kirk")`,
		},
		{
			name: "outer host runtime",
			src: `sandbox "host_dev" {
  runtime = "host"

  container_nesting {}
}`,
			want: `sandbox container_nesting is only supported with runtime podman, docker, nerdctl, or katacontainer (got "host")`,
		},
		{
			name: "inner nerdctl runtime",
			src: `sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"

  container_nesting {
    runtime = "nerdctl"
  }
}`,
			want: "sandbox container_nesting runtime must be podman or docker",
		},
		{
			name: "blank image",
			src: `sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"

  container_nesting {
    image = ""
  }
}`,
			want: "sandbox container_nesting image is required",
		},
		{
			name: "whitespace image",
			src: `sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"

  container_nesting {
    image = "bad\timage"
  }
}`,
			want: "sandbox container_nesting image must not contain whitespace",
		},
		{
			name: "image with leading whitespace",
			src: `sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"

  container_nesting {
    image = " bad-image"
  }
}`,
			want: "sandbox container_nesting image must not contain whitespace",
		},
		{
			name: "image with trailing whitespace",
			src: `sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"

  container_nesting {
    image = "bad-image "
  }
}`,
			want: "sandbox container_nesting image must not contain whitespace",
		},
		{
			name: "inner runtime with surrounding whitespace",
			src: `sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"

  container_nesting {
    runtime = " podman "
  }
}`,
			want: "sandbox container_nesting runtime must be podman or docker",
		},
		{
			name: "startup_timeout with surrounding whitespace",
			src: `sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"

  container_nesting {
    startup_timeout = " 45s "
  }
}`,
			want: "sandbox container_nesting startup_timeout must be a positive duration",
		},
		{
			name: "registry_mirror with leading whitespace",
			src: `sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"

  container_nesting {
    registry_mirror = " https://mirror.example.com"
  }
}`,
			want: "sandbox container_nesting registry_mirror must be a valid http(s) URL",
		},
		{
			name: "registry_mirror with trailing whitespace",
			src: `sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"

  container_nesting {
    registry_mirror = "https://mirror.example.com "
  }
}`,
			want: "sandbox container_nesting registry_mirror must be a valid http(s) URL",
		},
		{
			name: "unparseable startup_timeout",
			src: `sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"

  container_nesting {
    startup_timeout = "soon"
  }
}`,
			want: "sandbox container_nesting startup_timeout must be a positive duration",
		},
		{
			name: "zero startup_timeout",
			src: `sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"

  container_nesting {
    startup_timeout = "0s"
  }
}`,
			want: "sandbox container_nesting startup_timeout must be a positive duration",
		},
		{
			name: "negative startup_timeout",
			src: `sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"

  container_nesting {
    startup_timeout = "-30s"
  }
}`,
			want: "sandbox container_nesting startup_timeout must be a positive duration",
		},
		{
			name: "non http registry_mirror",
			src: `sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"

  container_nesting {
    registry_mirror = "ftp://mirror.example.com"
  }
}`,
			want: "sandbox container_nesting registry_mirror must be a valid http(s) URL",
		},
		{
			name: "registry_mirror without host",
			src: `sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"

  container_nesting {
    registry_mirror = "https://"
  }
}`,
			want: "sandbox container_nesting registry_mirror must be a valid http(s) URL",
		},
		{
			name: "registry_mirror with credentials",
			src: `sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"

  container_nesting {
    registry_mirror = "https://user:pass@mirror.example.com"
  }
}`,
			want: "sandbox container_nesting registry_mirror must not include credentials",
		},
		{
			name: "invalid nested cpus",
			src: `sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"

  container_nesting {
    resources {
      cpus = "0"
    }
  }
}`,
			want: "sandbox resources cpus must be a positive number",
		},
		{
			name: "invalid nested memory",
			src: `sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"

  container_nesting {
    resources {
      memory = "2x"
    }
  }
}`,
			want: "sandbox resources memory must use a container memory size",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := decodeSandboxBlock(t, tt.src)
			require.Error(t, err)
			require.Contains(t, err.Error(), tt.want)
		})
	}
}

func TestSandboxConfigValidateContainerNesting(t *testing.T) {
	valid := SandboxConfig{
		Runtime: "podman",
		Image:   "ghcr.io/example/go:1.27",
		Network: "none",
		ContainerNesting: &ContainerNestingSpec{
			Runtime:        "podman",
			Image:          DefaultNestedPodmanImage,
			Privileged:     true,
			StartupTimeout: DefaultNestingStartupTimeout,
		},
	}
	require.NoError(t, valid.Validate())

	for _, runtimeName := range []string{"podman", "docker", "nerdctl"} {
		cfg := cloneSandboxConfig(valid)
		cfg.Runtime = runtimeName
		require.NoError(t, cfg.Validate(), runtimeName)
	}

	tests := []struct {
		name   string
		mutate func(*SandboxConfig)
		want   string
	}{
		{
			name: "outer host runtime",
			mutate: func(c *SandboxConfig) {
				c.Runtime = "host"
				c.Network = "host"
				c.Image = ""
			},
			want: `sandbox container_nesting is only supported with runtime podman, docker, nerdctl, or katacontainer (got "host")`,
		},
		{
			name:   "outer kirk runtime",
			mutate: func(c *SandboxConfig) { c.Runtime = "kirk" },
			want:   `sandbox container_nesting is only supported with runtime podman, docker, nerdctl, or katacontainer (got "kirk")`,
		},
		{
			name:   "inner nerdctl runtime",
			mutate: func(c *SandboxConfig) { c.ContainerNesting.Runtime = "nerdctl" },
			want:   "sandbox container_nesting runtime must be podman or docker",
		},
		{
			name:   "inner empty runtime",
			mutate: func(c *SandboxConfig) { c.ContainerNesting.Runtime = "" },
			want:   "sandbox container_nesting runtime must be podman or docker",
		},
		{
			name:   "blank image",
			mutate: func(c *SandboxConfig) { c.ContainerNesting.Image = "" },
			want:   "sandbox container_nesting image is required",
		},
		{
			name:   "whitespace image",
			mutate: func(c *SandboxConfig) { c.ContainerNesting.Image = "docker:bad image" },
			want:   "sandbox container_nesting image must not contain whitespace",
		},
		{
			name:   "image with leading whitespace",
			mutate: func(c *SandboxConfig) { c.ContainerNesting.Image = " docker:27-dind-rootless" },
			want:   "sandbox container_nesting image must not contain whitespace",
		},
		{
			name:   "image with trailing whitespace",
			mutate: func(c *SandboxConfig) { c.ContainerNesting.Image = "docker:27-dind-rootless " },
			want:   "sandbox container_nesting image must not contain whitespace",
		},
		{
			name:   "unparseable startup_timeout",
			mutate: func(c *SandboxConfig) { c.ContainerNesting.StartupTimeout = "soon" },
			want:   "sandbox container_nesting startup_timeout must be a positive duration",
		},
		{
			name:   "zero startup_timeout",
			mutate: func(c *SandboxConfig) { c.ContainerNesting.StartupTimeout = "0s" },
			want:   "sandbox container_nesting startup_timeout must be a positive duration",
		},
		{
			name:   "negative startup_timeout",
			mutate: func(c *SandboxConfig) { c.ContainerNesting.StartupTimeout = "-1m" },
			want:   "sandbox container_nesting startup_timeout must be a positive duration",
		},
		{
			name:   "non http registry_mirror",
			mutate: func(c *SandboxConfig) { c.ContainerNesting.RegistryMirror = "ftp://mirror.example.com" },
			want:   "sandbox container_nesting registry_mirror must be a valid http(s) URL",
		},
		{
			name:   "registry_mirror without host",
			mutate: func(c *SandboxConfig) { c.ContainerNesting.RegistryMirror = "https://" },
			want:   "sandbox container_nesting registry_mirror must be a valid http(s) URL",
		},
		{
			name:   "registry_mirror with whitespace",
			mutate: func(c *SandboxConfig) { c.ContainerNesting.RegistryMirror = "https://mirror example.com" },
			want:   "sandbox container_nesting registry_mirror must be a valid http(s) URL",
		},
		{
			name:   "registry_mirror with leading whitespace",
			mutate: func(c *SandboxConfig) { c.ContainerNesting.RegistryMirror = " https://mirror.example.com" },
			want:   "sandbox container_nesting registry_mirror must be a valid http(s) URL",
		},
		{
			name:   "registry_mirror with trailing whitespace",
			mutate: func(c *SandboxConfig) { c.ContainerNesting.RegistryMirror = "https://mirror.example.com " },
			want:   "sandbox container_nesting registry_mirror must be a valid http(s) URL",
		},
		{
			name:   "registry_mirror with credentials",
			mutate: func(c *SandboxConfig) { c.ContainerNesting.RegistryMirror = "https://user:pass@mirror.example.com" },
			want:   "sandbox container_nesting registry_mirror must not include credentials",
		},
		{
			name:   "invalid nested cpus",
			mutate: func(c *SandboxConfig) { c.ContainerNesting.Resources = &ResourcesSpec{CPUs: "0"} },
			want:   "sandbox resources cpus must be a positive number",
		},
		{
			name:   "invalid nested memory",
			mutate: func(c *SandboxConfig) { c.ContainerNesting.Resources = &ResourcesSpec{Memory: "2x"} },
			want:   "sandbox resources memory must use a container memory size",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := cloneSandboxConfig(valid)
			tt.mutate(&cfg)
			require.ErrorContains(t, cfg.Validate(), tt.want)
		})
	}
}

func TestCloneSandboxConfigDeepCopiesContainerNesting(t *testing.T) {
	original := SandboxConfig{
		Runtime: "podman",
		Image:   "ghcr.io/example/go:1.27",
		Network: "none",
		ContainerNesting: &ContainerNestingSpec{
			Runtime:        "podman",
			Image:          DefaultNestedPodmanImage,
			Privileged:     true,
			StartupTimeout: DefaultNestingStartupTimeout,
			RegistryMirror: "https://mirror.example.com",
			Env:            map[string]string{"HTTP_PROXY": "http://proxy.internal:8080"},
			EnvRefs:        map[string]string{"HTTPS_PROXY": "HOST_HTTPS_PROXY"},
			Resources:      &ResourcesSpec{CPUs: "1", Memory: "2g"},
		},
	}

	cloned := cloneSandboxConfig(original)
	require.NotSame(t, original.ContainerNesting, cloned.ContainerNesting)
	require.NotSame(t, original.ContainerNesting.Resources, cloned.ContainerNesting.Resources)

	cloned.ContainerNesting.Runtime = "docker"
	cloned.ContainerNesting.RegistryMirror = "https://other.example.com"
	cloned.ContainerNesting.Env["HTTP_PROXY"] = "http://mutated:8080"
	cloned.ContainerNesting.EnvRefs["HTTPS_PROXY"] = "MUTATED_REF"
	cloned.ContainerNesting.Resources.CPUs = "8"

	require.Equal(t, "podman", original.ContainerNesting.Runtime)
	require.Equal(t, "https://mirror.example.com", original.ContainerNesting.RegistryMirror)
	require.Equal(t, "http://proxy.internal:8080", original.ContainerNesting.Env["HTTP_PROXY"])
	require.Equal(t, "HOST_HTTPS_PROXY", original.ContainerNesting.EnvRefs["HTTPS_PROXY"])
	require.Equal(t, "1", original.ContainerNesting.Resources.CPUs)
}

func TestSandboxBlockContainerNestingRejectsUnknownArgumentsAndBlocks(t *testing.T) {
	for name, tt := range map[string]struct {
		src  string
		want string
	}{
		"unknown argument": {
			src: `sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"

  container_nesting {
    bogus = "x"
  }
}`,
			want: `An argument named "bogus" is not expected here`,
		},
		"unknown block": {
			src: `sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"

  container_nesting {
    bogus {}
  }
}`,
			want: `Blocks of type "bogus" are not expected here`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := decodeSandboxBlock(t, tt.src)
			require.Error(t, err)
			require.Contains(t, err.Error(), tt.want)
		})
	}
}

// TestSandboxBlockContainerNestingSharedDerivationReachesUnplannedConfig proves
// that SandboxConfig() (the path used when a block was never planned) resolves
// the same defaults as ExecuteDuringPlan through the single shared helper.
func TestSandboxBlockContainerNestingSharedDerivationReachesUnplannedConfig(t *testing.T) {
	dockerImage := "docker:custom"
	block := &SandboxBlock{
		Runtime: "docker",
		Image:   ptrString("ghcr.io/example/go:1.27"),
		NestingBlocks: []ContainerNestingBlock{{
			Image: &dockerImage,
			ResourceBlocks: []ResourcesBlock{{
				CPUs:   "3",
				Memory: "6g",
			}},
		}},
	}

	cfg := block.SandboxConfig()
	require.NotNil(t, cfg.ContainerNesting)
	require.Equal(t, "docker", cfg.ContainerNesting.Runtime)
	require.Equal(t, "docker:custom", cfg.ContainerNesting.Image)
	require.True(t, cfg.ContainerNesting.Privileged)
	require.Equal(t, DefaultNestingStartupTimeout, cfg.ContainerNesting.StartupTimeout)
	require.NotNil(t, cfg.ContainerNesting.Resources)
	require.Equal(t, "3", cfg.ContainerNesting.Resources.CPUs)
	require.Equal(t, "6g", cfg.ContainerNesting.Resources.Memory)

	// The unplanned path must not alias the block's own slices/pointers.
	block.NestingBlocks[0].ResourceBlocks[0].CPUs = "9"
	require.Equal(t, "3", cfg.ContainerNesting.Resources.CPUs)
}

// TestSandboxBlockContainerNestingPreservesDeclaredStringsVerbatim proves the
// shared derivation helper never normalizes explicit container_nesting strings.
// Whitespace therefore reaches Validate() unchanged and is rejected there
// instead of being trimmed into an accepted, silently rewritten value.
func TestSandboxBlockContainerNestingPreservesDeclaredStringsVerbatim(t *testing.T) {
	image := " bad-image "
	mirror := " https://mirror.example.com "
	block := &SandboxBlock{
		Runtime: "podman",
		Image:   ptrString("ghcr.io/example/go:1.27"),
		NestingBlocks: []ContainerNestingBlock{{
			Image:          &image,
			RegistryMirror: &mirror,
		}},
	}

	derived, err := containerNestingSpec(block)
	require.NoError(t, err)
	require.Equal(t, " bad-image ", derived.Image)
	require.Equal(t, " https://mirror.example.com ", derived.RegistryMirror)

	require.ErrorContains(t, block.ExecuteDuringPlan(), "sandbox container_nesting image must not contain whitespace")
	require.Nil(t, block.plannedConfig, "a rejected container_nesting must not be persisted")
	require.Equal(t, cty.NilVal, block.planned)

	runtimeName := " podman "
	timeout := " 45s "
	unplanned := &SandboxBlock{
		Runtime: "podman",
		Image:   ptrString("ghcr.io/example/go:1.27"),
		NestingBlocks: []ContainerNestingBlock{{
			Runtime:        &runtimeName,
			StartupTimeout: &timeout,
		}},
	}
	derived, err = containerNestingSpec(unplanned)
	require.NoError(t, err)
	require.Equal(t, " podman ", derived.Runtime)
	require.Equal(t, " 45s ", derived.StartupTimeout)
	require.ErrorContains(t, unplanned.ExecuteDuringPlan(), "sandbox container_nesting runtime must be podman or docker")
	require.Nil(t, unplanned.plannedConfig)
}

func TestSandboxBlockSchedulingDecode(t *testing.T) {
	block, err := decodeSandboxBlock(t, `sandbox "gpu_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"

  constraint {
    attribute = "os"
    value     = "linux"
  }

  constraint {
    attribute = "meta.pool"
    operator  = "!="
    value     = "spot"
  }

  affinity {
    attribute = "cpu.model"
    operator  = "regexp"
    value     = "EPYC"
    weight    = 40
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

      affinity {
        attribute = "model"
        operator  = "regexp"
        value     = "H100"
        weight    = 80
      }
    }

    device "apple/gpu" {}
  }
}`)
	require.NoError(t, err)

	cfg := block.SandboxConfig()
	require.Equal(t, []ConstraintSpec{
		{Attribute: "os", Operator: "=", Value: "linux"},
		{Attribute: "meta.pool", Operator: "!=", Value: "spot"},
	}, cfg.Constraints)
	require.Equal(t, []AffinitySpec{
		{Attribute: "cpu.model", Operator: "regexp", Value: "EPYC", Weight: 40},
	}, cfg.Affinities)
	require.NotNil(t, cfg.Resources)
	require.Equal(t, "8", cfg.Resources.CPUs)
	require.Equal(t, "32g", cfg.Resources.Memory)
	require.Equal(t, []DeviceSpec{
		{
			Name:        "nvidia/gpu",
			Count:       2,
			Constraints: []ConstraintSpec{{Attribute: "memory", Operator: ">=", Value: "40g"}},
			Affinities:  []AffinitySpec{{Attribute: "model", Operator: "regexp", Value: "H100", Weight: 80}},
		},
		{Name: "apple/gpu", Count: 1},
	}, cfg.Resources.Devices)
}

func TestSandboxBlockSchedulingDefaults(t *testing.T) {
	block, err := decodeSandboxBlock(t, `sandbox "gpu_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"

  constraint {
    attribute = "os"
    value     = "linux"
  }

  affinity {
    attribute = "arch"
    value     = "arm64"
    weight    = 5
  }

  resources {
    device "gpu" {}
  }
}`)
	require.NoError(t, err)

	cfg := block.SandboxConfig()
	require.Equal(t, "=", cfg.Constraints[0].Operator)
	require.Equal(t, "=", cfg.Affinities[0].Operator)
	require.Equal(t, []DeviceSpec{{Name: "gpu", Count: 1}}, cfg.Resources.Devices)

	// An explicit count = 0 must stay 0 in the spec so validation rejects it.
	zero, err := decodeSandboxBlock(t, `sandbox "gpu_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"

  resources {
    device "gpu" {
      count = 0
    }
  }
}`)
	require.ErrorContains(t, err, "count must be at least 1")
	require.Equal(t, 0, zero.SandboxConfig().Resources.Devices[0].Count)
}

func TestSandboxBlockSchedulingKeepsValueShape(t *testing.T) {
	block, err := decodeSandboxBlock(t, `sandbox "gpu_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"

  constraint {
    attribute = "os"
    value     = "linux"
  }

  affinity {
    attribute = "arch"
    value     = "arm64"
    weight    = 5
  }

  resources {
    cpus = "4"

    device "gpu" {
      count = 2
    }
  }
}`)
	require.NoError(t, err)

	value := block.Value()
	require.Equal(t, cty.Object(map[string]cty.Type{
		"address": cty.String,
		"kind":    cty.String,
		"name":    cty.String,
		"runtime": cty.String,
		"image":   cty.String,
		"network": cty.String,
	}), value.Type())
}

func TestSandboxBlockHostSchedulingAccepted(t *testing.T) {
	block, err := decodeSandboxBlock(t, `sandbox "host_dev" {
  runtime = "host"

  constraint {
    attribute = "os"
    value     = "darwin"
  }

  affinity {
    attribute = "arch"
    value     = "arm64"
    weight    = 30
  }

  resources {
    cpus   = "8"
    memory = "32g"

    device "apple/gpu" {
      count = 2
    }
  }
}`)
	require.NoError(t, err)

	cfg := block.SandboxConfig()
	require.Equal(t, "host", cfg.Runtime)
	require.Equal(t, "host", cfg.Network)
	require.Equal(t, []ConstraintSpec{{Attribute: "os", Operator: "=", Value: "darwin"}}, cfg.Constraints)
	require.Equal(t, []AffinitySpec{{Attribute: "arch", Operator: "=", Value: "arm64", Weight: 30}}, cfg.Affinities)
	require.NotNil(t, cfg.Resources)
	require.Equal(t, "8", cfg.Resources.CPUs)
	require.Equal(t, "32g", cfg.Resources.Memory)
	require.Equal(t, []DeviceSpec{{Name: "apple/gpu", Count: 2}}, cfg.Resources.Devices)
}

func TestSandboxBlockHostSchedulingRejections(t *testing.T) {
	tests := []struct {
		name string
		src  string
		want string
	}{
		{
			name: "image",
			src: `sandbox "host_dev" {
  runtime = "host"
  image   = "alpine:latest"

  resources {
    cpus = "2"
  }
}`,
			want: `sandbox with runtime "host" must not set image`,
		},
		{
			name: "mount",
			src: `sandbox "host_dev" {
  runtime = "host"

  mount {
    source = "/var/cache"
    target = "/go/pkg/mod"
  }
}`,
			want: `sandbox with runtime "host" must not declare mount blocks`,
		},
		{
			name: "bridge network",
			src: `sandbox "host_dev" {
  runtime = "host"
  network = "bridge"
}`,
			want: `sandbox with runtime "host" only supports network = "host"`,
		},
		{
			name: "multiple resources",
			src: `sandbox "host_dev" {
  runtime = "host"

  resources {
    cpus = "2"
  }

  resources {
    cpus = "4"
  }
}`,
			want: `sandbox must have at most one resources block`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := decodeSandboxBlock(t, tt.src)
			require.ErrorContains(t, err, tt.want)
		})
	}
}

func TestSandboxConfigValidateScheduling(t *testing.T) {
	valid := func() SandboxConfig {
		return SandboxConfig{
			Runtime: "podman",
			Image:   "ghcr.io/example/go:1.27",
			Network: "none",
			Constraints: []ConstraintSpec{
				{Attribute: "os", Operator: "=", Value: "linux"},
				{Attribute: "meta.pool", Operator: "is_set"},
			},
			Affinities: []AffinitySpec{
				{Attribute: "meta.pool", Operator: "=", Value: "gpu-ci", Weight: 50},
			},
			Resources: &ResourcesSpec{
				CPUs:   "4",
				Memory: "8g",
				Devices: []DeviceSpec{{
					Name:        "nvidia/gpu",
					Count:       1,
					Constraints: []ConstraintSpec{{Attribute: "memory", Operator: ">=", Value: "40g"}},
					Affinities:  []AffinitySpec{{Attribute: "model", Operator: "regexp", Value: "H100", Weight: 80}},
				}},
			},
		}
	}
	require.NoError(t, valid().Validate())

	tests := []struct {
		name   string
		mutate func(*SandboxConfig)
		want   string
	}{
		{
			name:   "interpolated attribute",
			mutate: func(c *SandboxConfig) { c.Constraints[0].Attribute = "${node.os}" },
			want:   "must not use ${...} interpolation",
		},
		{
			name:   "empty attribute",
			mutate: func(c *SandboxConfig) { c.Constraints[0].Attribute = "" },
			want:   "must not be empty",
		},
		{
			name:   "whitespace attribute",
			mutate: func(c *SandboxConfig) { c.Constraints[0].Attribute = "cpu model" },
			want:   "must not contain whitespace",
		},
		{
			name:   "unknown node attribute",
			mutate: func(c *SandboxConfig) { c.Constraints[0].Attribute = "cpu.vendor" },
			want:   "not a supported node attribute",
		},
		{
			name:   "empty meta key",
			mutate: func(c *SandboxConfig) { c.Constraints[0].Attribute = "meta." },
			want:   "not a supported node attribute",
		},
		{
			name:   "unknown device attribute",
			mutate: func(c *SandboxConfig) { c.Resources.Devices[0].Constraints[0].Attribute = "cores" },
			want:   "not a supported device attribute",
		},
		{
			name: "invalid regexp",
			mutate: func(c *SandboxConfig) {
				c.Affinities[0] = AffinitySpec{Attribute: "os", Operator: "regexp", Value: "[", Weight: 10}
			},
			want: "does not compile",
		},
		{
			name: "invalid version",
			mutate: func(c *SandboxConfig) {
				c.Constraints[0] = ConstraintSpec{Attribute: "os", Operator: "version", Value: "!!!"}
			},
			want: "is invalid",
		},
		{
			name: "unsupported operator",
			mutate: func(c *SandboxConfig) {
				c.Constraints[0] = ConstraintSpec{Attribute: "os", Operator: "~~", Value: "linux"}
			},
			want: "unsupported constraint operator",
		},
		{
			name:   "weight above range",
			mutate: func(c *SandboxConfig) { c.Affinities[0].Weight = 120 },
			want:   "must be within [-100, 100]",
		},
		{
			name:   "zero weight",
			mutate: func(c *SandboxConfig) { c.Affinities[0].Weight = 0 },
			want:   "must not be zero",
		},
		{
			name:   "zero device count",
			mutate: func(c *SandboxConfig) { c.Resources.Devices[0].Count = 0 },
			want:   "count must be at least 1",
		},
		{
			name:   "empty device name",
			mutate: func(c *SandboxConfig) { c.Resources.Devices[0].Name = "" },
			want:   "must be \"gpu\", \"<vendor>/gpu\", or \"<vendor>/gpu/<model>\"",
		},
		{
			name:   "leading slash device name",
			mutate: func(c *SandboxConfig) { c.Resources.Devices[0].Name = "/gpu" },
			want:   "must be \"gpu\", \"<vendor>/gpu\", or \"<vendor>/gpu/<model>\"",
		},
		{
			name:   "doubled slash device name",
			mutate: func(c *SandboxConfig) { c.Resources.Devices[0].Name = "nvidia//gpu" },
			want:   "must be \"gpu\", \"<vendor>/gpu\", or \"<vendor>/gpu/<model>\"",
		},
		{
			name:   "four segment device name",
			mutate: func(c *SandboxConfig) { c.Resources.Devices[0].Name = "nvidia/gpu/x/y" },
			want:   "must be \"gpu\", \"<vendor>/gpu\", or \"<vendor>/gpu/<model>\"",
		},
		{
			name:   "non gpu device type",
			mutate: func(c *SandboxConfig) { c.Resources.Devices[0].Name = "nvidia/cpu" },
			want:   "must use device type \"gpu\"",
		},
		{
			name:   "duplicated device",
			mutate: func(c *SandboxConfig) { c.Resources.Devices = append(c.Resources.Devices, c.Resources.Devices[0]) },
			want:   "is duplicated",
		},
		{
			name:   "kirk devices",
			mutate: func(c *SandboxConfig) { c.Runtime = "kirk" },
			want:   "runtime \"kirk\" does not support resources.device blocks",
		},
		{
			name:   "is_set with value",
			mutate: func(c *SandboxConfig) { c.Constraints[1].Value = "linux" },
			want:   "does not take a value",
		},
		{
			name:   "equals with empty value",
			mutate: func(c *SandboxConfig) { c.Constraints[0].Value = "" },
			want:   "requires a value",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := valid()
			tt.mutate(&cfg)
			err := cfg.Validate()
			require.Error(t, err)
			require.ErrorContains(t, err, tt.want)
		})
	}
}

func TestSandboxConfigValidateNestedResourcesDevice(t *testing.T) {
	nested := func(devices []DeviceSpec) SandboxConfig {
		return SandboxConfig{
			Runtime: "podman",
			Image:   "ghcr.io/example/go:1.27",
			Network: "none",
			ContainerNesting: &ContainerNestingSpec{
				Runtime:        "podman",
				Image:          DefaultNestedPodmanImage,
				Privileged:     true,
				StartupTimeout: DefaultNestingStartupTimeout,
				Resources:      &ResourcesSpec{CPUs: "2", Devices: devices},
			},
		}
	}
	err := nested([]DeviceSpec{{Name: "gpu", Count: 1}}).Validate()
	require.ErrorContains(t, err, "sandbox container_nesting resources must not declare device blocks")
	require.NoError(t, nested(nil).Validate())

	_, err = decodeSandboxBlock(t, `sandbox "nesting_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"

  container_nesting {
    resources {
      cpus = "2"

      device "gpu" {
        count = 1
      }
    }
  }
}`)
	require.ErrorContains(t, err, "sandbox container_nesting resources must not declare device blocks")
}

func TestCloneSandboxConfigDeepCopiesScheduling(t *testing.T) {
	original := SandboxConfig{
		Runtime: "podman",
		Image:   "ghcr.io/example/go:1.27",
		Constraints: []ConstraintSpec{
			{Attribute: "os", Operator: "=", Value: "linux"},
		},
		Affinities: []AffinitySpec{
			{Attribute: "arch", Operator: "=", Value: "arm64", Weight: 10},
		},
		Resources: &ResourcesSpec{
			CPUs: "4",
			Devices: []DeviceSpec{{
				Name:        "nvidia/gpu",
				Count:       2,
				Constraints: []ConstraintSpec{{Attribute: "memory", Operator: ">=", Value: "40g"}},
				Affinities:  []AffinitySpec{{Attribute: "model", Operator: "=", Value: "H100", Weight: 20}},
			}},
		},
	}

	cloned := cloneSandboxConfig(original)
	cloned.Constraints[0].Attribute = "arch"
	cloned.Affinities[0].Weight = 99
	cloned.Resources.Devices[0].Name = "gpu"
	cloned.Resources.Devices[0].Constraints[0].Value = "8g"
	cloned.Resources.Devices[0].Affinities[0].Value = "A100"

	require.Equal(t, "os", original.Constraints[0].Attribute)
	require.Equal(t, 10, original.Affinities[0].Weight)
	require.Equal(t, "nvidia/gpu", original.Resources.Devices[0].Name)
	require.Equal(t, "40g", original.Resources.Devices[0].Constraints[0].Value)
	require.Equal(t, "H100", original.Resources.Devices[0].Affinities[0].Value)
}

// TestSandboxRuntimeEnumRejectsGVisor pins Issue #44: `gvisor` was removed from the
// supported runtime enum while every other documented runtime keeps decoding.
func TestSandboxRuntimeEnumRejectsGVisor(t *testing.T) {
	for _, runtimeName := range []string{"podman", "docker", "nerdctl", "katacontainer", "kirk"} {
		block, err := decodeSandboxBlock(t, fmt.Sprintf(`sandbox "ok_env" {
  runtime = %q
  image   = "alpine:latest"
}`, runtimeName))
		require.NoError(t, err, runtimeName)
		require.Equal(t, runtimeName, block.SandboxConfig().Runtime)
	}

	hostBlock, err := decodeSandboxBlock(t, `sandbox "host_env" {
  runtime = "host"
}`)
	require.NoError(t, err)
	require.Equal(t, "host", hostBlock.SandboxConfig().Runtime)

	_, err = decodeSandboxBlock(t, `sandbox "gone_env" {
  runtime = "gvisor"
  image   = "alpine:latest"
}`)
	require.Error(t, err)
	require.EqualError(t, err, "sandbox runtime must be podman, docker, nerdctl, katacontainer, kirk, or host")
}

// TestSandboxKataValidation pins blueprint 135: the isolated-kernel runtime
// (katacontainer) is a first-class container sandbox, but the Plan phase
// locks their network and nested-engine contract so Apply can never start a
// sandbox that has no loopback path for harness plugins.
func TestSandboxKataValidation(t *testing.T) {
	isolatedRuntimes := []string{KataRuntime}

	t.Run("isolated kernel runtime decodes with default bridge network", func(t *testing.T) {
		for _, runtimeName := range isolatedRuntimes {
			block, err := decodeSandboxBlock(t, fmt.Sprintf(`sandbox "iso_env" {
  runtime = %q
  image   = "alpine:latest"
}`, runtimeName))
			require.NoError(t, err, runtimeName)

			cfg := block.SandboxConfig()
			require.Equal(t, runtimeName, cfg.Runtime)
			require.Equal(t, "bridge", cfg.Network, "isolated kernels default to bridge")
			require.True(t, IsIsolatedKernelRuntime(runtimeName))
		}
		require.True(t, IsIsolatedKernelRuntime("  KataContainer  "))
		for _, runtimeName := range []string{"podman", "docker", "nerdctl", "host", "kirk", ""} {
			require.False(t, IsIsolatedKernelRuntime(runtimeName), runtimeName)
		}
	})

	t.Run("isolated kernel network is pinned to bridge at plan time", func(t *testing.T) {
		for _, runtimeName := range isolatedRuntimes {
			block, err := decodeSandboxBlock(t, fmt.Sprintf(`sandbox "iso_env" {
  runtime = %q
  image   = "alpine:latest"
  network = "bridge"
}`, runtimeName))
			require.NoError(t, err, runtimeName)
			require.Equal(t, "bridge", block.SandboxConfig().Network)

			for _, network := range []string{"host", "none"} {
				_, err := decodeSandboxBlock(t, fmt.Sprintf(`sandbox "iso_env" {
  runtime = %q
  image   = "alpine:latest"
  network = %q
}`, runtimeName, network))
				require.Error(t, err)
				require.EqualError(t, err, fmt.Sprintf(
					`sandbox with runtime %q only supports network = "bridge" (got %q): isolated-kernel runtimes require loopback port forwarding for harness plugins`,
					runtimeName, network))
			}
		}
	})

	t.Run("isolated kernel accepts cdi device requests while kirk stays rejected", func(t *testing.T) {
		for _, runtimeName := range isolatedRuntimes {
			_, err := decodeSandboxBlock(t, fmt.Sprintf(`sandbox "iso_env" {
  runtime = %q
  image   = "alpine:latest"

  resources {
    device "nvidia/gpu" {
      count = 1
    }
  }
}`, runtimeName))
			require.NoError(t, err, runtimeName)
		}

		_, err := decodeSandboxBlock(t, `sandbox "kirk_env" {
  runtime = "kirk"
  image   = "alpine:latest"

  resources {
    device "nvidia/gpu" {
      count = 1
    }
  }
}`)
		require.ErrorContains(t, err, `sandbox runtime "kirk" does not support resources.device blocks`)
	})

	t.Run("isolated kernel nesting defaults to the docker dind sidecar", func(t *testing.T) {
		for _, runtimeName := range isolatedRuntimes {
			block, err := decodeSandboxBlock(t, fmt.Sprintf(`sandbox "iso_env" {
  runtime = %q
  image   = "alpine:latest"

  container_nesting {}
}`, runtimeName))
			require.NoError(t, err, runtimeName)

			nesting := block.SandboxConfig().ContainerNesting
			require.NotNil(t, nesting)
			require.Equal(t, DockerRuntime, nesting.Runtime)
			require.Equal(t, DefaultNestedIsolatedDockerImg, nesting.Image)
			require.Equal(t, "docker:27-dind", nesting.Image)
		}
	})

	t.Run("isolated kernel nesting rejects a non docker nested engine", func(t *testing.T) {
		for _, runtimeName := range isolatedRuntimes {
			_, err := decodeSandboxBlock(t, fmt.Sprintf(`sandbox "iso_env" {
  runtime = %q
  image   = "alpine:latest"

  container_nesting {
    runtime = "podman"
  }
}`, runtimeName))
			require.Error(t, err)
			require.EqualError(t, err, fmt.Sprintf(
				`sandbox with runtime %q only supports container_nesting runtime "docker" (got "podman")`, runtimeName))
		}
	})

	t.Run("cpu nested virt is an allowlisted scheduling attribute", func(t *testing.T) {
		block, err := decodeSandboxBlock(t, `sandbox "iso_env" {
  runtime = "katacontainer"
  image   = "alpine:latest"

  constraint {
    attribute = "cpu.nested_virt"
    value     = "true"
  }

  affinity {
    attribute = "cpu.nested_virt"
    value     = "true"
    weight    = 50
  }
}`)
		require.NoError(t, err)

		cfg := block.SandboxConfig()
		require.Len(t, cfg.Constraints, 1)
		require.Equal(t, AttrCPUNestedVirt, cfg.Constraints[0].Attribute)
		require.Equal(t, "true", cfg.Constraints[0].Value)
		require.Len(t, cfg.Affinities, 1)
		require.Equal(t, AttrCPUNestedVirt, cfg.Affinities[0].Attribute)
		require.Equal(t, 50, cfg.Affinities[0].Weight)
	})
}
