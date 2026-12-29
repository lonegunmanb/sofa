package runtime

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	sandboxspec "github.com/lonegunmanb/sofa/nib/sandbox/spec"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestStage301cOmittedRootAcceptsLegacyAndNibDualRootPairs(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		root string
	}{
		{"legacy sofa pair", "/.sofa"},
		{"neutral nib pair", "/.nib"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			workspace := t.TempDir()
			require.NoError(t, os.Mkdir(filepath.Join(workspace, ".git"), 0o700))
			ro, rw := t.TempDir(), t.TempDir()
			require.NoError(t, os.Mkdir(filepath.Join(ro, "engine-tls"), 0o700))
			sandbox := dualRootTestSandbox(sandboxspec.KataRuntime)
			sandbox.ContainerNesting = &sandboxspec.ContainerNestingSpec{
				Runtime: "docker", Image: sandboxspec.DefaultNestedDockerImage,
				Privileged: true, StartupTimeout: sandboxspec.DefaultNestingStartupTimeout,
			}
			spec := ManagedContainerSpec{
				Sandbox: sandbox, HostOS: "linux", HostWorkspaceDir: workspace,
				ContainerName: "legacy-dual-root", PublishPluginPort: true,
				DualRootLayout: true,
				SystemMounts: []BindMount{
					{Source: ro, Target: tc.root + "/ro", ReadOnly: true},
					{Source: rw, Target: tc.root + "/rw"},
				},
				ExtraSymlinks: map[string]string{"reports": "rw/reports"},
			}
			layout, err := ManagedContainerLayout(spec)
			require.NoError(t, err)
			require.Equal(t, tc.root, layout.ContainerRoot)
			require.Len(t, layout.Args, 2)
			require.Contains(t, layout.Args[1], `dst="`+tc.root+`/`)
			otherRoot := "/.nib"
			if tc.root == "/.nib" {
				otherRoot = "/.sofa"
			}
			require.NotContains(t, layout.Args[1], otherRoot)

			descriptors, err := ManagedContainerMountDescriptors(spec, "")
			require.NoError(t, err)
			assert.Contains(t, descriptors, sandboxspec.MountDescriptor{Source: ro, Target: tc.root + "/ro", ReadOnly: true})
			assert.Contains(t, descriptors, sandboxspec.MountDescriptor{Source: rw, Target: tc.root + "/rw", ReadOnly: false})

			_, tmpVol := nestingVolumeNamesFor(spec.Brand.WithDefaults(), spec.ContainerName)
			args, err := buildRunArgsWithNesting(layout, "", &isolatedNestingAttach{
				networkName: nestingNetworkNameFor(spec.Brand.WithDefaults(), spec.ContainerName), tmpVol: tmpVol,
				sidecarIP: "172.18.0.9", tlsClientInNibRO: true,
			})
			require.NoError(t, err)
			mounts := extractVolumeFlags(t, args)
			require.Contains(t, mounts, ro+":"+tc.root+"/ro:ro")
			require.Contains(t, mounts, rw+":"+tc.root+"/rw:rw")
			var certPaths []string
			for _, env := range genericFlagValues(args, "-e", "--env") {
				if value, ok := strings.CutPrefix(env, "DOCKER_CERT_PATH="); ok {
					certPaths = append(certPaths, value)
				}
			}
			require.Equal(t, []string{tc.root + "/ro/engine-tls"}, certPaths)
		})
	}
}

func TestStage301cOmittedRootRejectsMixedAndReversedDualRootPairs(t *testing.T) {
	t.Parallel()
	workspace := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(workspace, ".git"), 0o700))
	ro, rw := t.TempDir(), t.TempDir()
	for _, tc := range []struct {
		name   string
		mounts []BindMount
	}{
		{"sofa ro with nib rw", []BindMount{
			{Source: ro, Target: "/.sofa/ro", ReadOnly: true},
			{Source: rw, Target: "/.nib/rw"},
		}},
		{"nib ro with sofa rw", []BindMount{
			{Source: ro, Target: "/.nib/ro", ReadOnly: true},
			{Source: rw, Target: "/.sofa/rw"},
		}},
		{"sofa reversed permissions", []BindMount{
			{Source: ro, Target: "/.sofa/ro", ReadOnly: false},
			{Source: rw, Target: "/.sofa/rw", ReadOnly: true},
		}},
		{"nib reversed permissions", []BindMount{
			{Source: ro, Target: "/.nib/ro", ReadOnly: false},
			{Source: rw, Target: "/.nib/rw", ReadOnly: true},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ManagedContainerLayout(ManagedContainerSpec{
				Sandbox:          dualRootTestSandbox(sandboxspec.PodmanRuntime),
				HostWorkspaceDir: workspace, HostOS: "linux", ContainerName: "invalid-dual-root",
				DualRootLayout: true, SystemMounts: tc.mounts,
			})
			require.ErrorContains(t, err, "dual-root mount layout requires both read-only and read-write security roots")
		})
	}
}
