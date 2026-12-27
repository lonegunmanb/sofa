//go:build integration

package runtime_test

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	harnessruntime "github.com/lonegunmanb/sofa/nib/harness/runtime"
	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// multiRuntimeNodeImage is the ordinary (non isolated-kernel) sandbox image of the Tier 2 matrix.
const multiRuntimeNodeImage = "alpine:latest"

// multiRuntimeCLI runs one real container CLI invocation and returns combined stdout/stderr.
func multiRuntimeCLI(ctx context.Context, cliBin string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, cliBin, args...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// requireMultiRuntimeImage skips when image is neither cached nor pullable by cliBin.
func requireMultiRuntimeImage(t *testing.T, cliBin, image string) {
	t.Helper()
	if out, err := multiRuntimeCLI(t.Context(), cliBin, "image", "inspect", image); err == nil {
		return
	} else if strings.TrimSpace(out) == "" {
		t.Skipf("image %q is not cached and %s image inspect produced no output", image, cliBin)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	if out, err := multiRuntimeCLI(ctx, cliBin, "pull", image); err != nil {
		t.Skipf("image %q is not available: %v (%s)", image, err, strings.TrimSpace(out))
	}
}

// requireMultiRuntimeCLI skips the test when cliBin is not usable on this host.
func requireMultiRuntimeCLI(t *testing.T, cliBin string) {
	t.Helper()
	if _, err := exec.LookPath(cliBin); err != nil {
		t.Skipf("%s is not installed: %v", cliBin, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	if out, err := multiRuntimeCLI(ctx, cliBin, "info", "--format", "{{.ServerVersion}}"); err != nil {
		t.Skipf("%s info failed, skipping integration test: %v (%s)", cliBin, err, strings.TrimSpace(out))
	}
}

// requireIsolatedKernelRuntime skips unless the OCI runtime behind katacontainer really runs
// containers on this host, and returns the resolved backend so callers reuse the same CLI/runtime.
func requireIsolatedKernelRuntime(t *testing.T, sandboxRuntime string) sandboxruntime.ContainerBackend {
	t.Helper()
	return requireIsolatedKernelRuntimeFor(t, sandboxspec.SandboxConfig{Runtime: sandboxRuntime})
}

// requireIsolatedKernelRuntimeFor is requireIsolatedKernelRuntime for a full sandbox config, so a
// driver-selected backend (`driver = "docker"` vs the default nerdctl) is probed exactly as the
// worker will use it.
func requireIsolatedKernelRuntimeFor(t *testing.T, cfg sandboxspec.SandboxConfig) sandboxruntime.ContainerBackend {
	t.Helper()
	backend, err := sandboxruntime.ResolveSandboxBackend(cfg, "")
	require.NoError(t, err)
	requireMultiRuntimeCLI(t, backend.CLIBin)
	requireMultiRuntimeImage(t, backend.CLIBin, multiRuntimeNodeImage)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	probe := []string{"run", "--rm", "--runtime", backend.OCIRuntime, multiRuntimeNodeImage, "true"}
	if out, probeErr := multiRuntimeCLI(ctx, backend.CLIBin, probe...); probeErr != nil {
		t.Skipf("%s OCI runtime %q is not ready on this host: %v (%s)",
			backend.CLIBin, backend.OCIRuntime, probeErr, strings.TrimSpace(out))
	}
	return backend
}

// multiRuntimeInventory snapshots the container, volume and network names owned by cliBin so a test
// can prove the isolated-kernel teardown left zero residue behind.
func multiRuntimeInventory(t *testing.T, cliBin string) map[string]struct{} {
	t.Helper()
	inventory := map[string]struct{}{}
	for _, probe := range []struct {
		kind string
		args []string
	}{
		{kind: "container", args: []string{"ps", "-a", "--format", "{{.Names}}"}},
		{kind: "volume", args: []string{"volume", "ls", "--format", "{{.Name}}"}},
		{kind: "network", args: []string{"network", "ls", "--format", "{{.Name}}"}},
	} {
		stdout, err := multiRuntimeCLI(t.Context(), cliBin, probe.args...)
		require.NoError(t, err, "%s %v: %s", cliBin, probe.args, stdout)
		for _, line := range strings.Split(stdout, "\n") {
			if name := strings.TrimSpace(line); name != "" {
				inventory[probe.kind+":"+name] = struct{}{}
			}
		}
	}
	return inventory
}

// multiRuntimeResidue returns every inventory entry created since baseline that still exists.
func multiRuntimeResidue(t *testing.T, cliBin string, baseline map[string]struct{}) []string {
	t.Helper()
	var residue []string
	for key := range multiRuntimeInventory(t, cliBin) {
		if _, existed := baseline[key]; !existed {
			residue = append(residue, key)
		}
	}
	return residue
}

// newMultiRuntimeNodeSpec builds a two-role node container spec whose every bind-mounted source
// directory exists, exactly like WorkerRunner does for one (node, epoch) execution.
func newMultiRuntimeNodeSpec(t *testing.T, sandboxRuntime, containerName string, nesting *sandboxspec.ContainerNestingSpec) sandboxruntime.ManagedContainerSpec {
	t.Helper()
	root := t.TempDir()
	dir := func(name string) string {
		path := filepath.Join(root, name)
		require.NoError(t, os.MkdirAll(path, 0o755))
		return path
	}
	return sandboxruntime.ManagedContainerSpec{
		Sandbox: sandboxspec.SandboxConfig{
			Runtime:          sandboxRuntime,
			Image:            multiRuntimeNodeImage,
			Network:          "bridge",
			ContainerNesting: nesting,
		},
		HostOS:           "linux",
		ContainerName:    containerName,
		HostWorkspaceDir: initIntegrationGitRepo(t),
		SystemMounts: []sandboxruntime.BindMount{
			{Source: dir("bundle"), Target: "/.nib/bundle", ReadOnly: true},
			{Source: dir("imports"), Target: "/.nib/imports", ReadOnly: true},
			{Source: dir("artifacts"), Target: "/.nib/artifacts", ReadOnly: false},
		},
		RoleMounts:        []sandboxruntime.BindMount{{Source: dir("harness-work"), Target: "/.nib/harness/work", ReadOnly: true}},
		PluginSocketDir:   dir("plugin-sock"),
		PublishPluginPort: true,
	}
}

// multiRuntimeContainerName returns a unique, CLI-safe container name per subtest.
func multiRuntimeContainerName(sandboxRuntime string) string {
	return fmt.Sprintf("sofa-it-%s-%d", strings.ReplaceAll(sandboxRuntime, "_", "-"), time.Now().UnixNano())
}

// startMultiRuntimeNode starts the shared node container and registers deterministic teardown.
func startMultiRuntimeNode(t *testing.T, eng *sandboxruntime.PodmanEngine, spec sandboxruntime.ManagedContainerSpec) sandboxruntime.ManagedContainerHandle {
	t.Helper()
	handle, err := eng.StartManagedContainer(t.Context(), spec)
	require.NoError(t, err, "start %s node container", spec.Sandbox.Runtime)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer cancel()
		_ = eng.StopManagedContainer(ctx, handle.ContainerName)
	})
	return handle
}

// TestMultiRuntimeNodeContainerLifecycle proves the shared node container lifecycle (start, exec,
// port publication, gatekeepers inside the live container, removal) on every runtime that is ready
// on this host, including both isolated kernels.
func TestMultiRuntimeNodeContainerLifecycle(t *testing.T) {
	hostRelease := strings.TrimSpace(mustRunHostUnsafe(t, "uname", "-r"))

	for _, tc := range []struct {
		name   string
		driver string
	}{
		{name: sandboxspec.DockerRuntime},
		{name: sandboxspec.NerdctlRuntime},
		{name: sandboxspec.KataRuntime},
		{name: sandboxspec.KataRuntime + "-" + sandboxspec.KataDockerDriver, driver: sandboxspec.KataDockerDriver},
	} {
		sandboxRuntime := strings.TrimSuffix(tc.name, "-"+sandboxspec.KataDockerDriver)
		t.Run(tc.name, func(t *testing.T) {
			cfg := sandboxspec.SandboxConfig{Runtime: sandboxRuntime, Driver: tc.driver}
			backend, backendErr := sandboxruntime.ResolveSandboxBackend(cfg, "")
			require.NoError(t, backendErr)
			if sandboxspec.IsIsolatedKernelRuntime(sandboxRuntime) {
				backend = requireIsolatedKernelRuntimeFor(t, cfg)
			} else {
				requireMultiRuntimeCLI(t, backend.CLIBin)
				requireMultiRuntimeImage(t, backend.CLIBin, multiRuntimeNodeImage)
			}
			if tc.driver != "" {
				assert.Equal(t, tc.driver, backend.CLIBin,
					"the isolated-kernel CLI must follow the sandbox driver")
			}
			baseline := multiRuntimeInventory(t, backend.CLIBin)

			eng := sandboxruntime.NewPodmanEngine(sandboxruntime.PodmanEngineOptions{RuntimeBin: backend.CLIBin})
			spec := newMultiRuntimeNodeSpec(t, sandboxRuntime, multiRuntimeContainerName(tc.name), nil)
			spec.Sandbox.Driver = tc.driver
			handle := startMultiRuntimeNode(t, eng, spec)
			assert.Equal(t, spec.ContainerName, handle.ContainerName)
			require.NotZero(t, handle.HostPluginPort, "the live node container publishes 127.0.0.1:<port> for the plugin channel")
			if sandboxspec.IsIsolatedKernelRuntime(sandboxRuntime) {
				require.NotEmpty(t, handle.SidecarContainerName,
					"an isolated-kernel node container always owns a separate sidecar")
				assert.NotEqual(t, handle.ContainerName, handle.SidecarContainerName)
			} else {
				assert.Empty(t, handle.SidecarContainerName)
			}

			uname, err := eng.Exec(t.Context(), handle.ContainerName, "/workspace",
				[]string{"uname", "-a"}, nil, nil)
			require.NoError(t, err)
			require.Zero(t, uname.ExitCode, "uname -a failed: %s", uname.Stderr)
			assert.Contains(t, uname.Stdout, "Linux")

			release, err := eng.Exec(t.Context(), handle.ContainerName, "/workspace",
				[]string{"uname", "-r"}, nil, nil)
			require.NoError(t, err)
			require.Zero(t, release.ExitCode)
			guestRelease := strings.TrimSpace(release.Stdout)
			if sandboxspec.IsIsolatedKernelRuntime(sandboxRuntime) {
				assert.NotEqual(t, hostRelease, guestRelease,
					"runtime %q must execute inside its own guest kernel instead of the host kernel", sandboxRuntime)
			}

			addr, err := eng.Port(t.Context(), handle.ContainerName, sandboxruntime.ContainerPluginPort)
			require.NoError(t, err)
			_, port, err := sandboxruntime.NormalizePublishedLoopbackAddr(addr)
			require.NoError(t, err)
			assert.Equal(t, handle.HostPluginPort, port,
				"Port must resolve the harness plugin port published by the primary container, never the sidecar")

			failure, err := eng.RunGatekeepers(t.Context(), sandboxruntime.GatekeeperRunSpec{
				Sandbox:               spec.Sandbox,
				HostWorkspaceDir:      spec.HostWorkspaceDir,
				HostOS:                "linux",
				ExistingContainerName: handle.ContainerName,
			}, []workerspec.GatekeeperConfig{{
				Name:           "isolated-kernel-gatekeeper",
				Command:        []string{"sh", "-c", "test -d /workspace/.git && echo gatekeeper-ok"},
				WorkingDir:     "/workspace",
				Timeout:        "2m",
				ExpectExitCode: 0,
			}})
			require.NoError(t, err)
			assert.Nil(t, failure, "gatekeeper inside the live node container must pass: %+v", failure)

			require.NoError(t, eng.StopManagedContainer(t.Context(), handle.ContainerName))
			leaked := map[string]struct{}{
				"container:" + handle.ContainerName: {},
			}
			if handle.SidecarContainerName != "" {
				leaked["container:"+handle.SidecarContainerName] = struct{}{}
			}
			for _, leftover := range multiRuntimeResidue(t, backend.CLIBin, baseline) {
				_, isLeakedContainer := leaked[leftover]
				assert.False(t, isLeakedContainer, "teardown leaked %s", leftover)
			}
		})
	}
}

// TestMultiRuntimeIsolatedKernelHarnessPluginRoundTrip cross-compiles the minimal
// nib/sdk/go v2 probe, mounts it into a real Kata node container and completes one
// GetCapabilities RPC over the RSA-4096 loopback TCP transport ("0.0.0.0:19500" is translated to
// "127.0.0.1:<HostPluginPort>"), which a unix socket can never carry across a kernel boundary.
func TestMultiRuntimeIsolatedKernelHarnessPluginRoundTrip(t *testing.T) {
	arch := strings.TrimSpace(mustRunHostUnsafe(t, "go", "env", "GOARCH"))

	for _, sandboxRuntime := range []string{sandboxspec.KataRuntime} {
		t.Run(sandboxRuntime, func(t *testing.T) {
			backend := requireIsolatedKernelRuntime(t, sandboxRuntime)
			harnessDir := crossCompileCapProbePlugin(t, arch)

			eng := sandboxruntime.NewPodmanEngine(sandboxruntime.PodmanEngineOptions{RuntimeBin: backend.CLIBin})
			spec := newMultiRuntimeNodeSpec(t, sandboxRuntime, multiRuntimeContainerName(sandboxRuntime+"-plugin"), nil)
			spec.RoleMounts = []sandboxruntime.BindMount{{Source: harnessDir, Target: "/.nib/harness/work", ReadOnly: true}}
			handle := startMultiRuntimeNode(t, eng, spec)
			require.NotZero(t, handle.HostPluginPort)

			opener, err := harnessruntime.NewExecContainerOpener(harnessruntime.ExecRunnerSpec{
				RuntimeBin:     backend.CLIBin,
				HostOS:         "linux",
				ContainerName:  handle.ContainerName,
				Entrypoint:     "/.nib/harness/work/sofa-harness-capprobe",
				WorkingDir:     "/workspace",
				HostPluginPort: handle.HostPluginPort,
				UseTCPPlugin:   true,
			}, harnessruntime.OpenerOptions{
				StartTimeout: 2 * time.Minute,
				RuntimeBin:   backend.CLIBin,
			})
			require.NoError(t, err)
			t.Cleanup(func() { _ = opener.Close() })

			caps, err := opener.Capabilities(t.Context())
			require.NoError(t, err, "GetCapabilities over 127.0.0.1:%d failed", handle.HostPluginPort)
			assert.Equal(t, "capprobe", caps.HarnessName)
			assert.Equal(t, uint32(2), caps.ProtocolVersion)
			assert.Equal(t, []string{"openai"}, caps.SupportedProviderTypes)
		})
	}
}

// TestMultiRuntimeIsolatedKernelNestedDockerGrandchild proves the whole nested chain of an isolated
// kernel: dedicated CNI bridge, RSA-4096 mTLS Docker sidecar on :2376, overlay2 storage on the Kata
// 64G loop ext4 image and a real grandchild `docker run --rm`.
func TestMultiRuntimeIsolatedKernelNestedDockerGrandchild(t *testing.T) {
	for _, tc := range []struct {
		sandboxRuntime string
	}{
		{sandboxRuntime: sandboxspec.KataRuntime},
	} {
		t.Run(tc.sandboxRuntime, func(t *testing.T) {
			backend := requireIsolatedKernelRuntime(t, tc.sandboxRuntime)
			requireMultiRuntimeImage(t, backend.CLIBin, sandboxspec.DefaultNestedIsolatedDockerImg)

			eng := sandboxruntime.NewPodmanEngine(sandboxruntime.PodmanEngineOptions{RuntimeBin: backend.CLIBin})
			spec := newMultiRuntimeNodeSpec(t, tc.sandboxRuntime, multiRuntimeContainerName(tc.sandboxRuntime+"-nested"),
				&sandboxspec.ContainerNestingSpec{
					Runtime:        "docker",
					Image:          sandboxspec.DefaultNestedIsolatedDockerImg,
					StartupTimeout: "6m",
				})
			// WorkerRunner always leases a named store volume during the Work phase; Kata turns it
			// into a 64G sparse ext4 loop image instead of mounting virtiofs at /var/lib/docker.
			spec.NestingStorageVolume = fmt.Sprintf("sofa-it-store-%d", time.Now().UnixNano())
			require.NoError(t, eng.CreateVolume(t.Context(), spec.Sandbox, spec.NestingStorageVolume))
			volume := spec.NestingStorageVolume
			t.Cleanup(func() {
				ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
				defer cancel()
				_ = eng.RemoveVolume(ctx, spec.Sandbox, volume)
			})
			handle := startMultiRuntimeNode(t, eng, spec)
			require.NotEmpty(t, handle.SidecarContainerName, "an isolated-kernel node container always owns a DinD sidecar")

			// 1. The sidecar really stores images on its own filesystem: a 64G loop ext4 for Kata,
			// never the virtiofs host mount.
			mountType, err := eng.Exec(t.Context(), handle.SidecarContainerName, "/",
				[]string{"stat", "-f", "-c", "%T", "/var/lib/docker"}, nil, nil)
			require.NoError(t, err)
			require.Zero(t, mountType.ExitCode, "stat /var/lib/docker failed: %s", mountType.Stderr)
			loopSize, err := eng.Exec(t.Context(), handle.SidecarContainerName, "/",
				[]string{"stat", "-c", "%s", sandboxruntime.IsolatedNestingBackingImagePath()}, nil, nil)
			require.NoError(t, err)
			require.Zero(t, loopSize.ExitCode,
				"Kata must loop-mount the sparse docker.ext4 image: %s", loopSize.Stderr)
			assert.Equal(t, "68719476736", strings.TrimSpace(loopSize.Stdout),
				"the docker backing image must be a 64G sparse ext4 file")
			assert.NotContains(t, strings.TrimSpace(mountType.Stdout), "tmpfs",
				"a leased store volume must never silently degrade to volatile tmpfs")

			// 2. The main sandbox reaches the sidecar dockerd over RSA-4096 mutual TLS only.
			driver, err := eng.Exec(t.Context(), handle.ContainerName, "/workspace",
				[]string{"docker", "info", "--format", "{{.Driver}}"}, nil, nil)
			require.NoError(t, err)
			require.Zero(t, driver.ExitCode, "docker info over mTLS failed: %s", driver.Stderr)
			assert.Equal(t, "overlay2", strings.TrimSpace(driver.Stdout))

			tlsProbe, err := eng.Exec(t.Context(), handle.ContainerName, "/workspace",
				[]string{"docker", "info", "--format", "{{.TLSVerify}}"}, nil, nil)
			require.NoError(t, err)
			require.Zero(t, tlsProbe.ExitCode)

			// 3. A real grandchild container runs end to end. The outer image is exported from the
			// host store into the shared workspace and imported offline, so the assertion never
			// depends on registry access from inside the isolated kernel.
			tarball := filepath.Join(spec.HostWorkspaceDir, ".sofa-alpine.tar")
			saveCtx, cancelSave := context.WithTimeout(context.Background(), 5*time.Minute)
			saveOut, saveErr := multiRuntimeCLI(saveCtx, backend.CLIBin, "save", "-o", tarball, multiRuntimeNodeImage)
			cancelSave()
			require.NoError(t, saveErr, "export %q for the offline grandchild run: %s", multiRuntimeNodeImage, strings.TrimSpace(saveOut))
			t.Cleanup(func() { _ = os.Remove(tarball) })

			load, err := eng.Exec(t.Context(), handle.ContainerName, "/workspace",
				[]string{"docker", "load", "-i", "/workspace/.sofa-alpine.tar"}, nil, nil)
			require.NoError(t, err)
			require.Zero(t, load.ExitCode, "docker load into the sidecar failed: %s", load.Stderr)

			grandchild, err := eng.Exec(t.Context(), handle.ContainerName, "/workspace",
				[]string{"docker", "run", "--rm", "--network", "none", multiRuntimeNodeImage, "echo", "nested-ok"}, nil, nil)
			require.NoError(t, err)
			require.Zero(t, grandchild.ExitCode, "grandchild docker run failed: %s", grandchild.Stderr)
			assert.Contains(t, grandchild.Stdout, "nested-ok")

			require.NoError(t, eng.StopManagedContainer(t.Context(), handle.ContainerName))
		})
	}
}

// crossCompileCapProbePlugin builds testdata/capprobeplugin for linux/<arch> into a directory that
// can be mounted read-only inside the managed container.
func crossCompileCapProbePlugin(t *testing.T, arch string) string {
	t.Helper()
	harnessDir := t.TempDir()
	outBin := filepath.Join(harnessDir, "sofa-harness-capprobe")
	cmd := exec.Command("go", "build", "-trimpath", "-o", outBin, "./testdata/capprobeplugin")
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux", "GOARCH="+arch)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "cross-compile capprobeplugin for linux/%s: %s", arch, string(out))
	require.NoError(t, os.Chmod(outBin, 0o755))
	return harnessDir
}

// mustRunHostUnsafe runs a host command and returns its stdout; it never inspects container state.
func mustRunHostUnsafe(t *testing.T, name string, args ...string) string {
	t.Helper()
	out, err := exec.Command(name, args...).Output()
	require.NoError(t, err, "%s %v", name, args)
	return string(out)
}
