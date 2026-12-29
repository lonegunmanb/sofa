package runtime

import (
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	sandboxspec "github.com/lonegunmanb/sofa/nib/sandbox/spec"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type qc283aMount struct {
	kind     string
	source   string
	target   string
	readOnly bool
}

type qc283aCommandRunner struct {
	runs [][]string
}

func (r *qc283aCommandRunner) Run(_ context.Context, _ string, args []string, _ io.Reader) (string, string, int, error) {
	r.runs = append(r.runs, slices.Clone(args))
	return "", "", 0, nil
}

func qc283aParseRunMounts(t *testing.T, args []string) []qc283aMount {
	t.Helper()
	var mounts []qc283aMount
	for i := 0; i+1 < len(args); i++ {
		switch args[i] {
		case "-v", "--volume":
			parts := strings.Split(args[i+1], ":")
			require.Len(t, parts, 3, "unexpected legacy volume flag %q", args[i+1])
			kind := "volume"
			if strings.HasPrefix(parts[0], "/") {
				kind = "bind"
			}
			mounts = append(mounts, qc283aMount{
				kind:     kind,
				source:   parts[0],
				target:   parts[1],
				readOnly: parts[2] == "ro",
			})
			i++
		case "--mount":
			mounts = append(mounts, qc283aParseStructuredMount(t, args[i+1]))
			i++
		}
	}
	return mounts
}

func qc283aParseStructuredMount(t *testing.T, raw string) qc283aMount {
	t.Helper()
	mount := qc283aMount{}
	for _, field := range strings.Split(raw, ",") {
		key, value, hasValue := strings.Cut(field, "=")
		if !hasValue {
			if key == "readonly" || key == "ro" {
				mount.readOnly = true
			}
			continue
		}
		switch key {
		case "type":
			mount.kind = value
		case "source", "src":
			mount.source = value
		case "target", "dst", "destination":
			mount.target = value
		case "readonly", "ro":
			mount.readOnly = value == "true" || value == "1"
		}
	}
	require.NotEmpty(t, mount.source, "structured mount missing source: %q", raw)
	require.NotEmpty(t, mount.target, "structured mount missing target: %q", raw)
	return mount
}

func qc283aFindMount(t *testing.T, mounts []qc283aMount, target string) qc283aMount {
	t.Helper()
	for _, mount := range mounts {
		if mount.target == target {
			return mount
		}
	}
	t.Fatalf("mount target %q not found in %+v", target, mounts)
	return qc283aMount{}
}

func qc283aHostPath(t *testing.T, mounts []qc283aMount, containerPath string) string {
	t.Helper()
	for _, mount := range mounts {
		if containerPath == mount.target {
			return mount.source
		}
		if suffix, ok := strings.CutPrefix(containerPath, mount.target+"/"); ok {
			return filepath.Join(mount.source, filepath.FromSlash(suffix))
		}
	}
	t.Fatalf("container path %q has no matching bind in %+v", containerPath, mounts)
	return ""
}

func qc283aGatekeeperArgv(t *testing.T, runArgs []string, image string) []string {
	t.Helper()
	entrypointIndex := slices.Index(runArgs, "--entrypoint")
	require.GreaterOrEqual(t, entrypointIndex, 0, "run args missing --entrypoint: %v", runArgs)
	imageIndex := slices.Index(runArgs, image)
	require.Greater(t, imageIndex, entrypointIndex, "run args missing image %q: %v", image, runArgs)
	argv := []string{runArgs[entrypointIndex+1]}
	return append(argv, runArgs[imageIndex+1:]...)
}

func qc283aRunOneShotGatekeeper(t *testing.T, root string, command []string) ([]string, []qc283aMount) {
	t.Helper()
	runner := &qc283aCommandRunner{}
	engine := NewPodmanEngine(PodmanEngineOptions{Runner: runner})
	failure, err := engine.RunCommands(context.Background(), CommandBatchSpec{
		Sandbox:          sandboxspec.SandboxConfig{Runtime: "podman", Image: "alpine:3.20", Network: "bridge"},
		Commands:         []CommandSpec{{Name: "qc-283a", Command: command, Timeout: "3s"}},
		HostOS:           "linux",
		HostWorkspaceDir: filepath.Join(root, "workspace"),
		ImportsDir:       filepath.Join(root, "imports"),
		ArtifactsDir:     filepath.Join(root, "artifacts"),
		BundleDir:        filepath.Join(root, "bundle"),
		ContainerRoot:    "/.sofa",
	})
	require.NoError(t, err)
	require.Nil(t, failure)
	for _, args := range runner.runs {
		if len(args) > 0 && args[0] == "run" {
			return qc283aGatekeeperArgv(t, args, "alpine:3.20"), qc283aParseRunMounts(t, args)
		}
	}
	t.Fatal("RunCommands did not invoke a one-shot container")
	return nil, nil
}

func qc283aStageGatekeeperFixtures(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	for _, dir := range []string{"workspace/config", "imports", "artifacts", "bundle/config"} {
		require.NoError(t, os.MkdirAll(filepath.Join(root, dir), 0o755))
	}
	for _, path := range []string{"imports/check.sh", "artifacts/result.json", "bundle/config/check.sh", "bundle/config/bundle-only.sh", "workspace/config/check.sh"} {
		require.NoError(t, os.WriteFile(filepath.Join(root, path), []byte("staged\n"), 0o644))
	}
	return root
}

func TestQC283AOneShotGatekeeperMountTargets(t *testing.T) {
	t.Parallel()
	root := qc283aStageGatekeeperFixtures(t)
	cases := []struct {
		name    string
		command []string
		want    []string
	}{
		{"legacy absolute", []string{"sh", "/.sofa/imports/check.sh", "/.sofa/artifacts/result.json", "/.sofa/bundle/config/check.sh"},
			[]string{"sh", "/.sofa/imports/check.sh", "/.sofa/artifacts/result.json", "/.sofa/bundle/config/check.sh"}},
		{"canonical absolute", []string{"sh", "/.sofa/ro/imports/check.sh", "/.sofa/rw/artifacts/result.json", "/.sofa/ro/bundle/config/check.sh"},
			[]string{"sh", "/.sofa/imports/check.sh", "/.sofa/artifacts/result.json", "/.sofa/bundle/config/check.sh"}},
		{"workspace relative wins", []string{"sh", "config/check.sh"}, []string{"sh", "config/check.sh"}},
		{"bundle relative relocates", []string{"sh", "config/bundle-only.sh"}, []string{"sh", "/.sofa/bundle/config/bundle-only.sh"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			argv, mounts := qc283aRunOneShotGatekeeper(t, root, tc.command)
			assert.Equal(t, tc.want, argv)
			assert.Equal(t, filepath.Join(root, "imports"), qc283aFindMount(t, mounts, "/.sofa/imports").source)
			assert.Equal(t, filepath.Join(root, "artifacts"), qc283aFindMount(t, mounts, "/.sofa/artifacts").source)
			assert.Equal(t, filepath.Join(root, "bundle"), qc283aFindMount(t, mounts, "/.sofa/bundle").source)
			for _, arg := range argv[1:] {
				if !strings.HasPrefix(arg, "/") {
					continue
				}
				hostPath := qc283aHostPath(t, mounts, arg)
				info, err := os.Stat(hostPath)
				require.NoError(t, err, "argv child %q must resolve to a staged file", arg)
				assert.False(t, info.IsDir())
			}
		})
	}
}

func qc283aRunSharedGatekeeper(t *testing.T, ws, bundle string, command []string) []string {
	t.Helper()
	runner := &qc283aCommandRunner{}
	engine := NewPodmanEngine(PodmanEngineOptions{Runner: runner})
	failure, err := engine.RunCommands(context.Background(), CommandBatchSpec{
		Sandbox:             sandboxspec.SandboxConfig{Runtime: "podman", Image: "nonroot:1", Network: "bridge"},
		Commands:            []CommandSpec{{Name: "shared", Command: command, Timeout: "3s"}},
		HostOS:              "linux",
		HostWorkspaceDir:    ws,
		ContainerName:       "shared-node",
		ContainerRoot:       "/.sofa",
		ContainerBundleRoot: ContainerROBundleDir,
		BundleDir:           bundle,
	})
	require.NoError(t, err)
	require.Nil(t, failure)
	for _, args := range runner.runs {
		if len(args) > 0 && args[0] == "exec" {
			require.GreaterOrEqual(t, len(args), len(command))
			return args[len(args)-len(command):]
		}
	}
	t.Fatal("shared RunCommands did not invoke exec")
	return nil
}

func TestQC283ASharedGatekeeperUsesCanonicalROBundle(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	ws, ro, rw := filepath.Join(root, "ws"), filepath.Join(root, "ro"), filepath.Join(root, "rw")
	bundle := filepath.Join(ro, "bundle")
	require.NoError(t, os.MkdirAll(filepath.Join(bundle, "config"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(ws, ".git"), 0o755))
	require.NoError(t, os.MkdirAll(rw, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(bundle, "config", "check.sh"), []byte("exit 0\n"), 0o644))

	descriptors, err := ManagedContainerMountDescriptors(ManagedContainerSpec{
		Sandbox:          sandboxspec.SandboxConfig{Runtime: "podman", Image: "nonroot:1", Network: "bridge"},
		HostOS:           "linux",
		ContainerName:    "shared-node",
		HostWorkspaceDir: ws,
		ContainerRoot:    "/.sofa",
		DualRootLayout:   true,
		SystemMounts: []BindMount{
			{Source: ro, Target: ContainerSofaRORoot, ReadOnly: true},
			{Source: rw, Target: ContainerSofaRWRoot, ReadOnly: false},
		},
	}, "")
	require.NoError(t, err)
	argv := qc283aRunSharedGatekeeper(t, ws, bundle, []string{"sh", "config/check.sh", "/.sofa/bundle/config/check.sh"})
	assert.Equal(t, []string{"sh", "/.sofa/ro/bundle/config/check.sh", "/.sofa/ro/bundle/config/check.sh"}, argv)
	for _, arg := range argv[1:] {
		hostPath := qc283aHostPath(t, qc283aDescriptorMounts(descriptors), arg)
		assert.FileExists(t, hostPath)
	}
	for _, descriptor := range descriptors {
		assert.NotEqual(t, "/.sofa/bundle", descriptor.Target, "shared dual-root must not rely on a flat bundle alias")
	}

	require.NoError(t, os.MkdirAll(filepath.Join(ws, "config"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(ws, "config", "check.sh"), []byte("workspace\n"), 0o644))
	assert.Equal(t, []string{"sh", "config/check.sh"}, qc283aRunSharedGatekeeper(t, ws, bundle, []string{"sh", "config/check.sh"}))
}

func TestQC283ASharedCommandsUseCanonicalDualRootTargets(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	ws := filepath.Join(root, "ws")
	ro := filepath.Join(root, "ro")
	rw := filepath.Join(root, "rw")
	bundle := filepath.Join(ro, "bundle")
	imports := filepath.Join(ro, "imports")
	artifacts := filepath.Join(rw, "artifacts")
	for _, dir := range []string{ws, filepath.Join(bundle, "config"), imports, artifacts} {
		require.NoError(t, os.MkdirAll(dir, 0o755))
	}
	for _, path := range []string{
		filepath.Join(bundle, "config", "check.sh"),
		filepath.Join(imports, "check.sh"),
		filepath.Join(artifacts, "result.json"),
	} {
		require.NoError(t, os.WriteFile(path, []byte("staged\n"), 0o644))
	}

	command := []string{
		"sh",
		"/.sofa/bundle/config/check.sh",
		"/.sofa/imports/check.sh",
		"/.sofa/artifacts/result.json",
	}
	runner := &qc283aCommandRunner{}
	engine := NewPodmanEngine(PodmanEngineOptions{Runner: runner})
	failure, err := engine.RunCommands(context.Background(), CommandBatchSpec{
		Sandbox:             sandboxspec.SandboxConfig{Runtime: "podman", Image: "nonroot:1", Network: "bridge"},
		Commands:            []CommandSpec{{Name: "shared", Command: command, Timeout: "3s"}},
		HostOS:              "linux",
		HostWorkspaceDir:    ws,
		ContainerName:       "shared-node",
		ContainerRoot:       "/.sofa",
		ContainerBundleRoot: ContainerROBundleDir,
		BundleDir:           bundle,
		ImportsDir:          imports,
		ArtifactsDir:        artifacts,
	})
	require.NoError(t, err)
	require.Nil(t, failure)
	require.Len(t, runner.runs, 1)
	args := runner.runs[0]
	require.Equal(t, "exec", args[0])
	require.GreaterOrEqual(t, len(args), len(command))
	assert.Equal(t, []string{
		"sh",
		ContainerROBundleDir + "/config/check.sh",
		ContainerROImportsDir + "/check.sh",
		ContainerRWArtifactsDir + "/result.json",
	}, args[len(args)-len(command):])
}

func qc283aDescriptorMounts(descriptors []sandboxspec.MountDescriptor) []qc283aMount {
	mounts := make([]qc283aMount, 0, len(descriptors))
	for _, descriptor := range descriptors {
		mounts = append(mounts, qc283aMount{source: descriptor.Source, target: descriptor.Target, readOnly: descriptor.ReadOnly})
	}
	return mounts
}

func TestQC283AColonContainerRootUsesStructuredMount(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	ws, bundle := filepath.Join(root, "workspace"), filepath.Join(root, "bundle")
	require.NoError(t, os.MkdirAll(ws, 0o755))
	require.NoError(t, os.MkdirAll(bundle, 0o755))
	layout := SessionMountLayout{
		Sandbox:          sandboxspec.SandboxConfig{Runtime: "docker", Image: "alpine:3.20", Network: "bridge"},
		HostOS:           "linux",
		HostWorkspaceDir: ws,
		ContainerRoot:    "/opt/team:v2",
		BundleDir:        bundle,
		Entrypoint:       "true",
	}
	args, err := BuildRunArgs(layout)
	require.NoError(t, err)
	mounts := qc283aParseRunMounts(t, args)
	mount := qc283aFindMount(t, mounts, "/opt/team:v2/bundle")
	assert.Equal(t, bundle, mount.source)
	assert.True(t, mount.readOnly)
	for i := 0; i+1 < len(args); i++ {
		if args[i] == "-v" {
			assert.NotContains(t, args[i+1], "team:v2", "colon target must not use legacy -v grammar")
		}
	}
	systemArgs, err := appendSystemMountArgs(nil, layout, "/opt/team:v2")
	require.NoError(t, err)
	systemDescriptors, err := appendLegacySystemMountDescriptors(nil, layout, "/opt/team:v2")
	require.NoError(t, err)
	flagMounts := qc283aParseRunMounts(t, systemArgs)
	require.Len(t, flagMounts, len(systemDescriptors))
	for i, descriptor := range systemDescriptors {
		assert.Equal(t, descriptor.Source, flagMounts[i].source)
		assert.Equal(t, descriptor.Target, flagMounts[i].target)
		assert.Equal(t, descriptor.ReadOnly, flagMounts[i].readOnly)
	}

	layout.ContainerRoot = ""
	defaultArgs, err := BuildRunArgs(layout)
	require.NoError(t, err)
	defaultMounts := qc283aParseRunMounts(t, defaultArgs)
	defaultBundle := qc283aFindMount(t, defaultMounts, "/.nib/bundle")
	assert.Equal(t, bundle, defaultBundle.source)
	assert.True(t, defaultBundle.readOnly)
	assert.True(t, slices.Contains(defaultArgs, bundle+":/.nib/bundle:ro"), "default root should keep legacy -v rendering")
}

func TestQC283AExtraMountTargetValidation(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	ws, bundle, extra := filepath.Join(root, "ws"), filepath.Join(root, "bundle"), filepath.Join(root, "extra")
	for _, dir := range []string{ws, bundle, extra} {
		require.NoError(t, os.MkdirAll(dir, 0o755))
	}
	base := SessionMountLayout{
		Sandbox:          sandboxspec.SandboxConfig{Runtime: "docker", Image: "alpine:3.20", Network: "bridge"},
		HostOS:           "linux",
		HostWorkspaceDir: ws,
		BundleDir:        bundle,
	}
	for _, target := range []string{"", "relative/path", "../escape", "/"} {
		layout := base
		layout.ExtraMounts = []BindMount{{Source: extra, Target: target}}
		_, err := BuildRunArgs(layout)
		require.Error(t, err, "BuildRunArgs must reject extra target %q", target)
		_, err = appendExtraMountDescriptors(nil, layout.ExtraMounts)
		require.Error(t, err, "descriptor builder must reject extra target %q", target)
	}
	base.ExtraMounts = []BindMount{{Source: extra, Target: "/.nib/extra"}}
	args, err := BuildRunArgs(base)
	require.NoError(t, err)
	assert.Equal(t, extra, qc283aFindMount(t, qc283aParseRunMounts(t, args), "/.nib/extra").source)
}

func qc283aSidecarStubDir(t *testing.T) (string, string) {
	t.Helper()
	stubDir := t.TempDir()
	logPath := filepath.Join(t.TempDir(), "calls.log")
	for _, name := range []string{"mount", "mkdir", "mknod", "truncate", "mkfs.ext4", "e2fsck", "xargs", "sed", "sleep", "chmod", "dockerd"} {
		body := "#!/bin/sh\nprintf '%s %s\\n' \"$0\" \"$*\" >> \"$QC283A_LOG\"\n"
		require.NoError(t, os.WriteFile(filepath.Join(stubDir, name), []byte(body), 0o755))
	}
	rootless := "#!/bin/sh\nprintf 'HOME=%s XDG=%s ARGS=%s\\n' \"$HOME\" \"$XDG_RUNTIME_DIR\" \"$*\" >> \"$QC283A_LOG\"\n"
	require.NoError(t, os.WriteFile(filepath.Join(stubDir, "dockerd-rootless.sh"), []byte(rootless), 0o755))
	return stubDir, logPath
}

func qc283aRunScriptWithStubs(t *testing.T, script string, extraEnv ...string) string {
	t.Helper()
	stubDir, logPath := qc283aSidecarStubDir(t)
	cmd := exec.Command("/bin/sh", "-c", script, "sh", "")
	cmd.Env = append([]string{"PATH=" + stubDir, "QC283A_LOG=" + logPath}, extraEnv...)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "sidecar script failed: %s", out)
	data, readErr := os.ReadFile(logPath)
	require.NoError(t, readErr)
	return string(data)
}

func TestQC283AIsolatedSidecarPathSerialization(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	ws := filepath.Join(root, "workspace")
	require.NoError(t, os.MkdirAll(ws, 0o755))
	layout := SessionMountLayout{
		Sandbox: sandboxspec.SandboxConfig{
			Runtime: "katacontainer", Image: "alpine:3.20", Network: "bridge",
			ContainerNesting: &sandboxspec.ContainerNestingSpec{Runtime: "docker", Image: sandboxspec.DefaultNestedIsolatedDockerImg, StartupTimeout: "30s"},
		},
		HostOS:               "linux",
		HostWorkspaceDir:     ws,
		ContainerRoot:        "/opt/O'Reilly",
		NestingStorageVolume: "sofa-store-backing",
	}
	args, err := BuildIsolatedSidecarRunArgs(layout, "sidecar", "sandbox-net", "sandbox-tmp", filepath.Join(root, "tls"))
	require.NoError(t, err)
	script := args[len(args)-3]
	if out, parseErr := exec.Command("/bin/sh", "-n", "-c", script).CombinedOutput(); parseErr != nil {
		t.Fatalf("generated isolated sidecar script has invalid shell syntax: %s", out)
	}
	envs := collectFlagValuesForTest(args, "-e")
	assert.Contains(t, envs, sidecarTLSServerDirEnv+"="+NestingTLSServerDir("/opt/O'Reilly"))
	assert.Contains(t, envs, sidecarBackingDirEnv+"="+nestingBackingDir("/opt/O'Reilly"))
	assert.NotContains(t, script, "O'Reilly", "configured paths must travel as shell data, not source")

	tlsDir := filepath.Join(t.TempDir(), "O'Reilly")
	backingDir := filepath.Join(t.TempDir(), "backing")
	require.NoError(t, os.MkdirAll(tlsDir, 0o755))
	require.NoError(t, os.MkdirAll(backingDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(tlsDir, sidecarTLSReadyFile), []byte("ready"), 0o644))
	calls := qc283aRunScriptWithStubs(t, script,
		sidecarTLSServerDirEnv+"="+tlsDir,
		sidecarBackingDirEnv+"="+backingDir,
		"HOME=/tmp",
	)
	assert.Contains(t, calls, "truncate -s 64G "+filepath.Join(backingDir, "docker.ext4"))
	assert.Contains(t, calls, "--tlscacert="+filepath.Join(tlsDir, sidecarTLSCAFile))
	assert.Contains(t, calls, "--tlscert="+filepath.Join(tlsDir, sidecarTLSServerCert))
	assert.Contains(t, calls, "--tlskey="+filepath.Join(tlsDir, sidecarTLSServerKey))
}

func TestQC283AOrdinaryDockerSidecarHomeSerialization(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	ws := filepath.Join(root, "workspace")
	require.NoError(t, os.MkdirAll(ws, 0o755))
	layout := SessionMountLayout{
		Sandbox: sandboxspec.SandboxConfig{
			Runtime: "docker", Image: "alpine:3.20", Network: "bridge",
			ContainerNesting: &sandboxspec.ContainerNestingSpec{Runtime: "docker", Image: sandboxspec.DefaultNestedDockerImage, Privileged: true, StartupTimeout: "30s"},
		},
		HostOS:           "linux",
		HostWorkspaceDir: ws,
		HomeDir:          "/opt/O'Reilly",
	}
	args, err := BuildSidecarRunArgs(layout, "sidecar", "sandbox-sock", "sandbox-tmp")
	require.NoError(t, err)
	envs := collectFlagValuesForTest(args, "-e")
	assert.Contains(t, envs, "HOME=/opt/O'Reilly")
	assert.Contains(t, envs, sidecarHomeEnv+"=/opt/O'Reilly")
	assert.Contains(t, envs, sidecarXDGRuntimeEnv+"=/opt/nib-xdg")
	script := args[len(args)-3]
	if out, parseErr := exec.Command("/bin/sh", "-n", "-c", script).CombinedOutput(); parseErr != nil {
		t.Fatalf("generated docker sidecar script has invalid shell syntax: %s", out)
	}
	assert.NotContains(t, script, "O'Reilly", "HOME must travel as environment data")
	calls := qc283aRunScriptWithStubs(t, script,
		sidecarHomeEnv+"=/opt/O'Reilly",
		sidecarXDGRuntimeEnv+"=/opt/nib-xdg",
	)
	assert.Contains(t, calls, "HOME=/opt/O'Reilly XDG=/opt/nib-xdg ARGS=--host="+ContainerNestingSocketURI)
}

func TestQC283AR2IsolatedSidecarNamedStorageVolume(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	ws, tlsDir := filepath.Join(root, "workspace"), filepath.Join(root, "tls")
	require.NoError(t, os.MkdirAll(ws, 0o755))
	require.NoError(t, os.MkdirAll(tlsDir, 0o755))
	layout := SessionMountLayout{
		Sandbox: sandboxspec.SandboxConfig{
			Runtime: "katacontainer", Image: "alpine:3.20", Network: "bridge",
			ContainerNesting: &sandboxspec.ContainerNestingSpec{
				Runtime: "docker", Image: sandboxspec.DefaultNestedIsolatedDockerImg, StartupTimeout: "30s",
			},
		},
		HostOS:               "linux",
		HostWorkspaceDir:     ws,
		ContainerRoot:        "/opt/team:v2",
		NestingStorageVolume: "nib-test-images",
	}
	args, err := BuildIsolatedSidecarRunArgs(layout, "sidecar", "sandbox-net", "sandbox-tmp", tlsDir)
	require.NoError(t, err)
	mounts := qc283aParseRunMounts(t, args)
	store := qc283aFindMount(t, mounts, "/opt/team:v2/docker-backing")
	assert.Equal(t, "volume", store.kind)
	assert.Equal(t, "nib-test-images", store.source)
	assert.False(t, store.readOnly)
	tls := qc283aFindMount(t, mounts, NestingTLSServerDir("/opt/team:v2"))
	assert.Equal(t, "bind", tls.kind)
	assert.Equal(t, tlsDir, tls.source)
	assert.True(t, tls.readOnly)
	assert.NotContains(t, args, "nib-test-images:/opt/team:v2/docker-backing:rw")

	layout.ContainerRoot = ""
	defaultArgs, err := BuildIsolatedSidecarRunArgs(layout, "sidecar", "sandbox-net", "sandbox-tmp", tlsDir)
	require.NoError(t, err)
	defaultStore := qc283aFindMount(t, qc283aParseRunMounts(t, defaultArgs), "/.nib/docker-backing")
	assert.Equal(t, "volume", defaultStore.kind)
	assert.Equal(t, "nib-test-images", defaultStore.source)
	assert.Contains(t, defaultArgs, "nib-test-images:/.nib/docker-backing:rw", "default root must retain the named-store legacy flag")
}
