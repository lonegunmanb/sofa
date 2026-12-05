package runner

import (
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestShortNodePluginSocketDirBridgesLongEpochPaths pins the Linux sun_path fix: the epoch plugin
// socket directory is derived from TempRoot, the run id and the node segment, so dialing it directly
// overflows the 108-byte unix socket pathname limit for ordinary long runs. The host must dial
// through a short private alias that still resolves to the epoch-owned mount.
func TestShortNodePluginSocketDirBridgesLongEpochPaths(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the short plugin socket path only applies to unix-socket hosts")
	}
	mountDir := filepath.Join(t.TempDir(),
		strings.Repeat("run-", 12),
		strings.Repeat("n", 57)+"-e1-0123456789ab",
		"plugin-sock")
	require.NoError(t, os.MkdirAll(mountDir, 0o700))

	const socketName = "plugin123456"
	directPath := filepath.Join(mountDir, socketName)
	require.Greater(t, len(directPath), 107, "the fixture must overflow the unix socket pathname limit")

	if direct, err := net.Listen("unix", directPath); err == nil {
		_ = direct.Close()
		t.Fatalf("the fixture must overflow sun_path, but binding %q succeeded", directPath)
	}

	dialDir, err := shortNodePluginSocketDir(mountDir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.Remove(dialDir) })

	dialPath := filepath.Join(dialDir, socketName)
	require.Less(t, len(dialPath), 108, "the shortened dial path must fit a unix socket pathname")

	listener, err := net.Listen("unix", dialPath)
	require.NoError(t, err, "the host must be able to bind a socket through the short alias")
	defer func() { _ = listener.Close() }()

	// The socket really landed in the epoch-owned directory the container mounts, so a
	// container-created socket is reachable through the alias.
	info, err := os.Lstat(filepath.Join(mountDir, socketName))
	require.NoError(t, err, "the alias must resolve to the epoch plugin socket directory")
	require.NotZero(t, info.Mode())

	accepted := make(chan error, 1)
	go func() {
		conn, acceptErr := listener.Accept()
		if acceptErr != nil {
			accepted <- acceptErr
			return
		}
		_ = conn.Close()
		accepted <- nil
	}()
	conn, err := net.Dial("unix", dialPath)
	require.NoError(t, err)
	require.NoError(t, conn.Close())
	require.NoError(t, <-accepted)
}

// TestNodeContainerSpecForCarriesAssignedDevices pins the slice 066 device handoff: the node
// container is created with exactly the device IDs the registry granted for this lease, so the
// runtime never widens a workload to the host's full device set.
func TestNodeContainerSpecForCarriesAssignedDevices(t *testing.T) {
	t.Parallel()

	spec := nodeContainerSpecFor(nodeContainerStartParams{
		Req: NodeExecutionRequest{
			AllocatedDevices: []string{"GPU-1", "GPU-3"},
		},
		HostOS: "linux",
	}, "/harness/work", "/harness/qc", "/sock", false)

	require.Equal(t, []string{"GPU-1", "GPU-3"}, spec.AllocatedDevices)

	// The assignment must be a defensive copy: later mutation of the request cannot leak a
	// different device set into the started container.
	req := NodeExecutionRequest{AllocatedDevices: []string{"GPU-1"}}
	bare := nodeContainerSpecFor(nodeContainerStartParams{Req: req, HostOS: "linux"}, "/h/w", "/h/q", "/s", false)
	req.AllocatedDevices[0] = "GPU-9"
	require.Equal(t, []string{"GPU-1"}, bare.AllocatedDevices)

	cpuOnly := nodeContainerSpecFor(nodeContainerStartParams{Req: NodeExecutionRequest{}, HostOS: "linux"}, "/h/w", "/h/q", "/s", false)
	require.Empty(t, cpuOnly.AllocatedDevices, "a CPU-only lease must not gain devices")
}
