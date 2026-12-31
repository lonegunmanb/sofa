package planner

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lonegunmanb/golden"
	"github.com/lonegunmanb/sofa/internal/plan"
	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
)

func TestIssue206SandboxMountOverlayPlanAdversarial(t *testing.T) {
	// Probe 1: N/A (this planner validation has no background operations or lifecycle hooks).
	// Probe 2: N/A (overlay is an option on a mount, with no new keys or quotas).
	// Probe 3: Check the resolved mount and rejected configurations, including the legacy default.
	// Probe 4: N/A (planning this block does not write any state outside the plan).
	// Probe 5: Decode workflow files and plan them through the production planner.
	for _, tc := range []struct {
		name, runtime, mountOptions string
		wantError                   []string
		wantOverlay                 bool
	}{
		{name: "ordinary Podman mount", runtime: "podman"},
		{name: "Podman overlay", runtime: "podman", mountOptions: "overlay = true", wantOverlay: true},
		{name: "Podman overlay with explicit false", runtime: "podman", mountOptions: "overlay = true\nread_only = false", wantOverlay: true},
		{name: "Podman read-only conflict", runtime: "podman", mountOptions: "overlay = true\nread_only = true", wantOverlay: true, wantError: []string{"overlay", "read_only"}},
		{name: "host", runtime: "host", mountOptions: "overlay = true", wantOverlay: true, wantError: []string{"mount"}},
		{name: "docker", runtime: "docker", mountOptions: "overlay = true", wantOverlay: true, wantError: []string{"overlay", "podman"}},
		{name: "katacontainer", runtime: "katacontainer", mountOptions: "overlay = true", wantOverlay: true, wantError: []string{"overlay", "podman"}},
		{name: "gvisor", runtime: "gvisor", mountOptions: "overlay = true", wantOverlay: true, wantError: []string{"runtime"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			image := `image = "alpine:3.20"`
			if tc.runtime == "host" {
				image = ""
			}
			dir := t.TempDir()
			writePlannerFile(t, filepath.Join(dir, "workflow.sofa.hcl"), fmt.Sprintf(`
sandbox "cache" {
  runtime = %q
  %s
  mount {
    source = "/cache/go modules"
    target = "/go/pkg/mod"
    %s
  }
}
`, tc.runtime, image, tc.mountOptions))
			cfg := newTestPlanner(t, dir, nil)
			initPlanner(t, cfg, dir)
			err := cfg.RunPlan()
			if len(tc.wantError) > 0 {
				require.Error(t, err)
				message := strings.ToLower(strings.ReplaceAll(err.Error(), dir, "<workflow directory>"))
				require.NotContains(t, message, "decode error:")
				for _, term := range tc.wantError {
					require.Contains(t, message, term)
				}
				return
			}
			require.NoError(t, err)
			blocks := golden.Blocks[*sandboxspec.SandboxBlock](cfg)
			require.Len(t, blocks, 1)
			require.Equal(t, []sandboxspec.MountSpec{{
				Source: "/cache/go modules", Target: "/go/pkg/mod", ReadOnly: !tc.wantOverlay, Overlay: tc.wantOverlay,
			}}, blocks[0].SandboxConfig().Mounts)
		})
	}
}

func TestIssue206SandboxMountOverlayPlanJSON(t *testing.T) {
	// Use the sandbox projection used by ExportPlan, independently of HCL decoding.
	mounts := []sandboxspec.MountSpec{
		{Source: "/cache/go modules", Target: "/go/pkg/mod", Overlay: true},
		{Source: "/cache/toolchain", Target: "/opt/toolchain", ReadOnly: true},
	}
	planned, err := plan.New(plan.Args{Nodes: []plan.NodeSpec{{
		Address: "sandbox.cache", Kind: "sandbox",
		Config: encodeSandboxConfig(sandboxspec.SandboxConfig{
			Runtime: "podman", Image: "alpine:3.20", Network: "bridge", Mounts: mounts,
		}),
	}}})
	require.NoError(t, err)
	wire, err := plan.Marshal(planned)
	require.NoError(t, err)
	decoded, err := plan.Unmarshal(wire)
	require.NoError(t, err)
	nodes := decoded.Nodes()
	require.Len(t, nodes, 1)
	got := nodes[0].Config.GetAttr("mounts").AsValueSlice()
	require.Len(t, got, len(mounts))
	for i, mount := range mounts {
		require.Equal(t, cty.StringVal(mount.Source), got[i].GetAttr("source"))
		require.Equal(t, cty.StringVal(mount.Target), got[i].GetAttr("target"))
		require.Equal(t, cty.BoolVal(mount.ReadOnly), got[i].GetAttr("read_only"))
	}
	require.Equal(t, cty.True, got[0].AsValueMap()["overlay"])
	if value, present := got[1].AsValueMap()["overlay"]; present {
		require.Equal(t, cty.False, value)
	}
}

func TestIssue206SandboxMountOverlayRejectsColonPathsAtPlanTime(t *testing.T) {
	for _, tc := range []struct {
		name, source, target string
	}{
		{name: "colon in source", source: "/tmp/cache:v2", target: "/cache"},
		{name: "colon in target", source: "/tmp/cache", target: "/opt/cache:v2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			writePlannerFile(t, filepath.Join(dir, "workflow.sofa.hcl"), fmt.Sprintf(`
sandbox "cache" {
  runtime = "podman"
  image = "alpine:3.20"
  mount {
    source = %q
    target = %q
    overlay = true
  }
}
`, tc.source, tc.target))
			cfg := newTestPlanner(t, dir, nil)
			initPlanner(t, cfg, dir)
			err := cfg.RunPlan()
			require.Error(t, err)
			message := strings.ToLower(err.Error())
			require.Contains(t, message, "overlay")
			require.Contains(t, message, "colon-free")
		})
	}

	dir := t.TempDir()
	writePlannerFile(t, filepath.Join(dir, "workflow.sofa.hcl"), `
sandbox "cache" {
  runtime = "podman"
  image = "alpine:3.20"
  mount {
    source = "/tmp/cache:v2"
    target = "/opt/cache:v2"
    read_only = true
  }
}
`)
	cfg := newTestPlanner(t, dir, nil)
	initPlanner(t, cfg, dir)
	require.NoError(t, cfg.RunPlan())
}
