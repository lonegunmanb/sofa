package runtime_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"testing"

	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
	sandboxspec "github.com/lonegunmanb/sofa/nib/sandbox/spec"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func dualRootITFlagValue(args []string, flag string) (string, bool) {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == flag {
			return args[i+1], true
		}
	}
	return "", false
}

func dualRootITVolumeModes(args []string) map[string]string {
	modes := make(map[string]string, len(args)/2)
	for i := 0; i+1 < len(args); i++ {
		if args[i] != "-v" && args[i] != "--volume" {
			continue
		}
		raw := args[i+1]
		modeSep := strings.LastIndex(raw, ":")
		if modeSep <= 0 {
			continue
		}
		targetSep := strings.LastIndex(raw[:modeSep], ":")
		if targetSep <= 0 {
			continue
		}
		modes[raw[targetSep+1:modeSep]] = raw[modeSep+1:]
	}
	return modes
}

func TestStage16DualRootKataProbeAndLabelLayoutsRenderWithoutDaemon(t *testing.T) {
	fixture := dualRootITPrepareFixture(t)
	spec := dualRootITSpec(fixture, sandboxspec.KataRuntime, "sofa-s16-kata-qc")
	require.Equal(t, "bridge", spec.Sandbox.Network, "Kata requires bridge networking")
	require.True(t, spec.PublishPluginPort, "Kata requires loopback plugin publication")

	for _, tc := range []struct {
		name   string
		layout func(sandboxruntime.ManagedContainerSpec) (sandboxruntime.SessionMountLayout, error)
	}{
		{name: "probe", layout: dualRootITProbeLayout},
		{name: "detached label check", layout: dualRootITLabelCheckLayout},
	} {
		t.Run(tc.name, func(t *testing.T) {
			layout, err := tc.layout(spec)
			require.NoError(t, err)
			require.True(t, layout.PublishPluginPort, "Kata must retain loopback plugin publication")
			args, err := sandboxruntime.BuildRunArgs(layout)
			require.NoError(t, err)
			published, ok := dualRootITFlagValue(args, "-p")
			require.True(t, ok, "Kata run args must publish the plugin port: %v", args)
			assert.Equal(t, "127.0.0.1::19500", published)
			modes := dualRootITVolumeModes(args)
			assert.Equal(t, "ro", modes[sandboxruntime.ContainerSofaRORoot], "dual-root RO mount must be read-only")
			assert.Equal(t, "rw", modes[sandboxruntime.ContainerSofaRWRoot], "dual-root RW mount must be read-write")
		})
	}
}

func TestStage16DualRootProbeRedirectionCapturesReadOnlyDiagnostic(t *testing.T) {
	require.Contains(t, dualRootITProbeScript, `if { printf 'ro-bad' > /.sofa/ro/imports/forbidden.txt; } 2>/.sofa/rw/qc-repros/ro-err.txt; then`,
		"probe must redirect stderr on the surrounding group before attempting the failing open")
	shell, err := exec.LookPath("sh")
	if err != nil {
		t.Skipf("POSIX shell unavailable: %v", err)
	}
	tmp := t.TempDir()
	targetDir := filepath.Join(tmp, "target-dir")
	require.NoError(t, os.MkdirAll(targetDir, 0o755))
	errFile := filepath.Join(tmp, "ro-err.txt")
	script := `if { printf 'ro-bad' > "$1"; } 2>"$2"; then echo UNEXPECTED_RO_WRITE; exit 1; fi`
	cmd := exec.Command(shell, "-c", script, "stage16-probe", targetDir, errFile)
	var stdout, stderr strings.Builder
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	require.NoError(t, cmd.Run())
	assert.Empty(t, stderr.String(), "redirection diagnostic must not escape to the parent stderr")
	captured, readErr := os.ReadFile(errFile)
	require.NoError(t, readErr)
	assert.NotEmpty(t, string(captured), "the intended stderr capture must contain the open diagnostic")
}

const dualRootITUIDProbeNamespaceScript = `set -eu
"$6" --bind "$1" "$2"
"$6" -o remount,bind,ro "$2"
"$6" --bind "$3" "$4"
exec sh -c "$5"
`

const dualRootITUtilLinux2381UnshareFixture = `#!/bin/sh
set -eu
map_users=0
map_groups=0
check_map() {
	case "$2" in
		all|subids)
			printf "unshare: invalid mapping '%s' for %s on util-linux 2.38.1\n" "$2" "$1" >&2
			exit 1
			;;
		*,*,*) ;;
		*)
			printf "unshare: could not parse ID: '%s'\n" "$2" >&2
			exit 1
			;;
	esac
	if [ "$1" = "--map-users" ]; then
		map_users=$((map_users + 1))
	else
		map_groups=$((map_groups + 1))
	fi
}
for arg in "$@"; do
	case "$arg" in
		--map-users=*|--map-groups=*)
			check_map "${arg%%=*}" "${arg#*=}"
			;;
		--map-users|--map-groups)
			printf "unshare: option '%s' requires an argument\n" "$arg" >&2
			exit 1
			;;
		--map-subids)
			printf "unshare: unrecognized option '--map-subids'\n" >&2
			exit 1
			;;
	esac
done
if [ "$map_users" -gt 1 ] || [ "$map_groups" -gt 1 ]; then
	printf "unshare: multiple mapping ranges are not supported by util-linux 2.38.1\n" >&2
	exit 1
fi
if [ -n "${SOFA_REAL_UNSHARE:-}" ]; then
	exec "$SOFA_REAL_UNSHARE" "$@"
fi
exit 0
`

func dualRootITUIDProbeUnshareOptions() []string {
	return []string{"--map-user=65534", "--map-group=65534", "--keep-caps", "-m"}
}

func dualRootITUIDProbeUnshareArgs(sofaRO, mountRO, sofaRW, mountRW, mountBin, probeScript string) []string {
	return append(dualRootITUIDProbeUnshareOptions(),
		"sh", "-c", dualRootITUIDProbeNamespaceScript, "stage16-ns",
		sofaRO, mountRO, sofaRW, mountRW, probeScript, mountBin,
	)
}

func dualRootITRequireUIDProbeCapability(t *testing.T, command []string, mountBin string, extraEnv ...string) {
	t.Helper()
	tmp := t.TempDir()
	src := filepath.Join(tmp, "src")
	dst := filepath.Join(tmp, "dst")
	require.NoError(t, os.MkdirAll(src, 0o755))
	require.NoError(t, os.MkdirAll(dst, 0o755))
	script := `set -eu
"$3" --bind "$1" "$2"
"$3" -o remount,bind,ro "$2"
test "$(id -u)" = "65534"
`
	args := append(dualRootITUIDProbeUnshareOptions(), "sh", "-c", script, "stage16-preflight", src, dst, mountBin)
	argv := append(append([]string{}, command[1:]...), args...)
	cmd := exec.CommandContext(t.Context(), command[0], argv...)
	if len(extraEnv) > 0 {
		cmd.Env = append(os.Environ(), extraEnv...)
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Skipf("private mount namespace with read-only bind and UID 65534 unavailable: %v (%s)", err, strings.TrimSpace(string(out)))
	}
}

func dualRootITRunUIDProbe(t *testing.T, command []string, mountBin string, extraEnv ...string) dualRootITFixture {
	t.Helper()
	fixture := dualRootITPrepareFixture(t)
	require.NoError(t, os.Chmod(fixture.execRoot, 0o755))
	mountRoot, err := os.MkdirTemp("", "sofa-s16-ns-")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(mountRoot) })
	require.NoError(t, os.Chmod(mountRoot, 0o755))
	mountRO := filepath.Join(mountRoot, "ro")
	mountRW := filepath.Join(mountRoot, "rw")
	require.NoError(t, os.MkdirAll(mountRO, 0o755))
	require.NoError(t, os.MkdirAll(mountRW, 0o755))

	probeScript := strings.ReplaceAll(dualRootITProbeScript, "/.sofa", mountRoot)
	args := dualRootITUIDProbeUnshareArgs(fixture.sofaRO, mountRO, fixture.sofaRW, mountRW, mountBin, probeScript)
	argv := append(append([]string{}, command[1:]...), args...)
	cmd := exec.CommandContext(t.Context(), command[0], argv...)
	if len(extraEnv) > 0 {
		cmd.Env = append(os.Environ(), extraEnv...)
	}
	out, runErr := cmd.CombinedOutput()
	require.NoError(t, runErr, "UID 65534 read-only bind probe failed: %s", out)
	assert.Contains(t, string(out), "DUAL_ROOT_PROBE_OK")
	return fixture
}

func dualRootITAssertUIDProbeOutcome(t *testing.T, fixture dualRootITFixture) {
	t.Helper()
	written, err := os.ReadFile(filepath.Join(fixture.sofaRW, "qc-repros", "written.txt"))
	require.NoError(t, err)
	assert.Equal(t, "rw-ok", string(written))
	control, err := os.ReadFile(filepath.Join(fixture.sofaRW, "control-imports", "forbidden.txt"))
	require.NoError(t, err, "UID 65534 must be able to write the same target in a read-write control mount")
	assert.Equal(t, "rw-control", string(control))
	hello, err := os.ReadFile(filepath.Join(fixture.sofaRO, "imports", "hello.txt"))
	require.NoError(t, err)
	assert.Equal(t, "hello-ro", string(hello), "read-only fixture content must remain unchanged")
	_, statErr := os.Lstat(filepath.Join(fixture.sofaRO, "imports", "forbidden.txt"))
	assert.True(t, os.IsNotExist(statErr), "read-only bind must reject container writes")
	diagnostic, err := os.ReadFile(filepath.Join(fixture.sofaRW, "qc-repros", "ro-err.txt"))
	require.NoError(t, err)
	assert.Contains(t, strings.ToLower(string(diagnostic)), "read-only file system")
}

func TestStage16DualRootUID65534ReadOnlyBindAndControl(t *testing.T) {
	if goruntime.GOOS != "linux" {
		t.Skip("read-only bind regression requires Linux mount and user namespaces")
	}
	if os.Geteuid() != 0 {
		t.Skip("read-only bind regression requires root")
	}
	unshare, err := exec.LookPath("unshare")
	if err != nil {
		t.Skipf("unshare unavailable: %v", err)
	}
	mountBin, err := exec.LookPath("mount")
	if err != nil {
		t.Skipf("mount unavailable: %v", err)
	}
	command := []string{unshare}
	dualRootITRequireUIDProbeCapability(t, command, mountBin)

	fixture := dualRootITRunUIDProbe(t, command, mountBin)
	dualRootITAssertUIDProbeOutcome(t, fixture)
}

func TestStage16DualRootUIDProbeUtilLinux2381Syntax(t *testing.T) {
	shell, err := exec.LookPath("sh")
	if err != nil {
		t.Skipf("POSIX shell unavailable: %v", err)
	}
	fixturePath := filepath.Join(t.TempDir(), "unshare-2.38.1-fixture")
	require.NoError(t, os.WriteFile(fixturePath, []byte(dualRootITUtilLinux2381UnshareFixture), 0o755))

	t.Run("fixture rejects previous colon mapping syntax", func(t *testing.T) {
		oldArgs := []string{
			"--map-users=0:0:1", "--map-users=65534:65534:1",
			"--map-groups=0:0:1", "--map-groups=65534:65534:1", "-m",
			"sh", "-c", "true",
		}
		out, runErr := exec.Command(shell, append([]string{fixturePath}, oldArgs...)...).CombinedOutput()
		require.Error(t, runErr, "util-linux 2.38.1 fixture must reject the previous colon mapping syntax")
		assert.Contains(t, string(out), "could not parse ID: '0:0:1'")
	})

	t.Run("probe arguments use util-linux 2.38.1 accepted syntax", func(t *testing.T) {
		args := dualRootITUIDProbeUnshareArgs("/ro", "/mnt/ro", "/rw", "/mnt/rw", "/bin/mount", "true")
		out, runErr := exec.Command(shell, append([]string{fixturePath}, args...)...).CombinedOutput()
		require.NoError(t, runErr, "UID probe unshare arguments must be accepted by util-linux 2.38.1: %s", out)
	})

	t.Run("probe through fixture asserts UID 65534, EROFS capture, unchanged RO content, and RW control", func(t *testing.T) {
		if goruntime.GOOS != "linux" {
			t.Skip("read-only bind regression requires Linux mount and user namespaces")
		}
		if os.Geteuid() != 0 {
			t.Skip("read-only bind regression requires root")
		}
		realUnshare, lookErr := exec.LookPath("unshare")
		if lookErr != nil {
			t.Skipf("unshare unavailable: %v", lookErr)
		}
		mountBin, lookErr := exec.LookPath("mount")
		if lookErr != nil {
			t.Skipf("mount unavailable: %v", lookErr)
		}
		env := "SOFA_REAL_UNSHARE=" + realUnshare
		command := []string{shell, fixturePath}
		dualRootITRequireUIDProbeCapability(t, command, mountBin, env)

		fixture := dualRootITRunUIDProbe(t, command, mountBin, env)
		dualRootITAssertUIDProbeOutcome(t, fixture)
	})
}

func dualRootITInspectJSON(t *testing.T, labelValue string) string {
	t.Helper()
	encoded, err := json.Marshal([]map[string]any{{
		"Config": map[string]any{
			"Labels": map[string]string{sandboxspec.ContainerdNerdctlMountsLabelKey: labelValue},
		},
	}})
	require.NoError(t, err)
	return string(encoded)
}

func TestStage16DualRootLabelCheckFailsOnLaunchErrorAndChecksFullLimit(t *testing.T) {
	fixture := dualRootITPrepareFixture(t)
	spec := dualRootITSpec(fixture, sandboxspec.NerdctlRuntime, "sofa-s16-label-regression")

	t.Run("ordinary detached launch error fails and cleanup is registered before launch", func(t *testing.T) {
		cleanupRegistered := false
		cleanupBeforeLaunch := false
		fake := func(_ context.Context, _ string, args ...string) (string, error) {
			if len(args) > 0 && args[0] == "run" {
				cleanupBeforeLaunch = cleanupRegistered
				return "detached launch failed", errors.New("exit status 125")
			}
			return "", nil
		}
		_, err := dualRootITExecuteLabelCheck(t.Context(), sandboxspec.NerdctlRuntime, spec, fake, func(func()) {
			cleanupRegistered = true
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "container launch failed")
		assert.True(t, cleanupBeforeLaunch, "bounded cleanup must be registered before the detached launch")
	})

	t.Run("successful launch asserts nonempty label and full byte limit", func(t *testing.T) {
		atLimit := strings.Repeat("x", sandboxspec.ContainerdMountLabelByteLimit-len(sandboxspec.ContainerdNerdctlMountsLabelKey))
		fake := func(_ context.Context, _ string, args ...string) (string, error) {
			if len(args) > 0 && args[0] == "inspect" {
				return dualRootITInspectJSON(t, atLimit), nil
			}
			return "", nil
		}
		outcome, err := dualRootITExecuteLabelCheck(t.Context(), sandboxspec.NerdctlRuntime, spec, fake, nil)
		require.NoError(t, err)
		assert.Equal(t, sandboxspec.ContainerdMountLabelByteLimit, outcome.ActualBytes)
		assert.LessOrEqual(t, outcome.Budget.LabelBytes, sandboxspec.ContainerdMountLabelByteLimit)
	})

	t.Run("empty label is rejected", func(t *testing.T) {
		fake := func(_ context.Context, _ string, args ...string) (string, error) {
			if len(args) > 0 && args[0] == "inspect" {
				return dualRootITInspectJSON(t, ""), nil
			}
			return "", nil
		}
		_, err := dualRootITExecuteLabelCheck(t.Context(), sandboxspec.NerdctlRuntime, spec, fake, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "empty")
	})

	t.Run("one byte over the limit is rejected", func(t *testing.T) {
		overLimit := strings.Repeat("x", sandboxspec.ContainerdMountLabelByteLimit-len(sandboxspec.ContainerdNerdctlMountsLabelKey)+1)
		fake := func(_ context.Context, _ string, args ...string) (string, error) {
			if len(args) > 0 && args[0] == "inspect" {
				return dualRootITInspectJSON(t, overLimit), nil
			}
			return "", nil
		}
		_, err := dualRootITExecuteLabelCheck(t.Context(), sandboxspec.NerdctlRuntime, spec, fake, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "exceeds")
	})
}
