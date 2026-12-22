//go:build !windows

package runtime

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// newExecShimRuntime writes a fake container runtime CLI that implements only what the shared
// epoch container exec path uses: `exec [-i] [-w dir] [-e K=V ...] <container> cmd args...`.
// It runs the command locally so a real ExecContainerRunner drives a real harness plugin process
// tree without a container runtime.
func newExecShimRuntime(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "fake-runtime.sh")
	script := `#!/bin/sh
if [ "$1" != "exec" ]; then
  echo "fake-runtime: unexpected command: $*" >&2
  exit 2
fi
shift
while [ $# -gt 0 ]; do
  case "$1" in
    -i) shift ;;
    -w) shift 2 ;;
    -e) export "$2"; shift 2 ;;
    *) break ;;
  esac
done
container="$1"
shift
exec "$@"
`
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake runtime: %v", err)
	}
	return path
}

// writeTreeEntrypoint launches the real harness plugin as a child plus a helper process with a
// long-lived grandchild, recording every PID so the test can verify the whole tree dies together.
func writeTreeEntrypoint(t *testing.T, pluginBin, pidDir string) string {
	t.Helper()
	helper := filepath.Join(pidDir, "helper.sh")
	helperScript := fmt.Sprintf("#!/bin/sh\nsleep 60 &\necho $! > '%s'\nwait\n", filepath.Join(pidDir, "grandchild.pid"))
	if err := os.WriteFile(helper, []byte(helperScript), 0o755); err != nil {
		t.Fatalf("write helper: %v", err)
	}
	entry := filepath.Join(pidDir, "entrypoint.sh")
	entryScript := fmt.Sprintf(`#!/bin/sh
echo $$ > '%s'
'%s' &
echo $! > '%s'
'%s' &
echo $! > '%s'
wait
`,
		filepath.Join(pidDir, "wrapper.pid"),
		pluginBin,
		filepath.Join(pidDir, "plugin.pid"),
		helper,
		filepath.Join(pidDir, "helper.pid"),
	)
	if err := os.WriteFile(entry, []byte(entryScript), 0o755); err != nil {
		t.Fatalf("write entrypoint: %v", err)
	}
	return entry
}

func freeLoopbackPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve port: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	if err := ln.Close(); err != nil {
		t.Fatalf("close reserved port: %v", err)
	}
	return port
}

func readPIDFile(path string) (int, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil {
		return 0, fmt.Errorf("parse pid %q: %w", raw, err)
	}
	return pid, nil
}

func processAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	if err := syscall.Kill(pid, 0); err != nil {
		return false
	}
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return false
	}
	text := string(raw)
	idx := strings.LastIndex(text, ")")
	if idx < 0 || idx+2 >= len(text) {
		return true
	}
	return text[idx+2] != 'Z'
}

func waitForTreePIDs(t *testing.T, pidDir string) []int {
	t.Helper()
	names := []string{"wrapper.pid", "plugin.pid", "helper.pid", "grandchild.pid"}
	pids := make([]int, 0, len(names))
	deadline := time.Now().Add(5 * time.Second)
	for _, name := range names {
		var pid int
		for {
			read, err := readPIDFile(filepath.Join(pidDir, name))
			if err == nil && read > 0 {
				pid = read
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for %s: %v", name, err)
			}
			time.Sleep(10 * time.Millisecond)
		}
		pids = append(pids, pid)
	}
	for _, pid := range pids {
		if !processAlive(pid) {
			t.Fatalf("process %d from %s is not alive after start", pid, pidDir)
		}
	}
	return pids
}

func waitForPIDsDead(t *testing.T, pids []int, within time.Duration) {
	t.Helper()
	deadline := time.Now().Add(within)
	for {
		allDead := true
		for _, pid := range pids {
			if processAlive(pid) {
				allDead = false
				break
			}
		}
		if allDead {
			return
		}
		if time.Now().After(deadline) {
			for _, pid := range pids {
				t.Logf("pid %d alive=%v", pid, processAlive(pid))
			}
			t.Fatalf("process tree did not die within %s", within)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func startRealSharedContainerOpener(t *testing.T) (*GRPCClientOpener, []int) {
	t.Helper()
	pluginBin := buildRelaunchLoopbackPlugin(t)
	pidDir := t.TempDir()
	shim := newExecShimRuntime(t)
	entry := writeTreeEntrypoint(t, pluginBin, pidDir)
	port := freeLoopbackPort(t)
	spec := ExecRunnerSpec{
		RuntimeBin:          shim,
		HostOS:              "darwin", // TCP mode: the fake shim runs the plugin locally.
		ContainerName:       "shared-epoch-container",
		Entrypoint:          entry,
		HostPluginPort:      port,
		ContainerPluginPort: port,
	}
	opener, err := NewExecContainerOpener(spec, OpenerOptions{StartTimeout: 20 * time.Second})
	if err != nil {
		t.Fatalf("start real ExecContainerOpener: %v", err)
	}
	t.Cleanup(func() { _ = opener.Close() })
	pids := waitForTreePIDs(t, pidDir)
	t.Cleanup(func() {
		for _, pid := range pids {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	})
	return opener, pids
}

// TestExecContainerRunnerEmergencyKillKillsTreeBeforeCancel proves the production
// ExecContainerRunner shared-container path kills the wrapper and its plugin/helper/grandchild
// descendants BEFORE procCancel wakes task cancellation.
func TestExecContainerRunnerEmergencyKillKillsTreeBeforeCancel(t *testing.T) {
	opener, pids := startRealSharedContainerOpener(t)

	opener.mu.Lock()
	origCancel := opener.procCancel
	var cancelCalled atomic.Bool
	var treeDeadAtCancel atomic.Bool
	opener.procCancel = func() {
		cancelCalled.Store(true)
		alive := false
		for _, pid := range pids {
			if processAlive(pid) {
				alive = true
				break
			}
		}
		treeDeadAtCancel.Store(!alive)
		origCancel()
	}
	opener.mu.Unlock()

	killed := EmergencyKillActiveHarnessProcesses(context.Background())
	if killed < 1 {
		t.Fatalf("expected at least one harness killed, got %d", killed)
	}
	if !cancelCalled.Load() {
		t.Fatal("procCancel was not invoked")
	}
	if !treeDeadAtCancel.Load() {
		t.Fatal("harness process tree was still alive when task cancellation was woken; ForceStop must kill the whole tree first")
	}
	waitForPIDsDead(t, pids, 2*time.Second)
}

// TestExecContainerRunnerEmergencyKillWinsOverDelayedOrdinaryTeardown reproduces the real race:
// a cancelled task starts ordinary opener teardown (which waits on the still-running wrapper),
// and E-Stop arrives while the opener is closing. The opener must stay kill-discoverable and the
// whole in-container process tree must die immediately instead of waiting for container removal.
func TestExecContainerRunnerEmergencyKillWinsOverDelayedOrdinaryTeardown(t *testing.T) {
	opener, pids := startRealSharedContainerOpener(t)

	closeDone := make(chan struct{})
	go func() {
		defer close(closeDone)
		_ = opener.Close()
	}()

	// Wait until ordinary teardown has marked the opener closed and is blocked waiting for the
	// still-running process tree (its Kill waits on the wrapper that keeps the helper alive).
	deadline := time.Now().Add(2 * time.Second)
	for {
		opener.mu.Lock()
		closed := opener.closed
		opener.mu.Unlock()
		if closed {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("ordinary teardown never started")
		}
		time.Sleep(5 * time.Millisecond)
	}

	select {
	case <-closeDone:
		t.Fatal("ordinary teardown finished before E-Stop; delayed teardown path was not exercised")
	default:
	}

	stillAlive := 0
	for _, pid := range pids {
		if processAlive(pid) {
			stillAlive++
		}
	}
	if stillAlive == 0 {
		t.Fatal("ordinary teardown already killed the tree; delayed removal race was not exercised")
	}

	started := time.Now()
	killed := EmergencyKillActiveHarnessProcesses(context.Background())
	elapsed := time.Since(started)
	if killed < 1 {
		t.Fatalf("closing opener must remain discoverable for E-Stop, got killed=%d", killed)
	}
	if elapsed > emergencyForceStopTimeout+500*time.Millisecond {
		t.Fatalf("E-Stop harness kill took %s, expected bounded by %s", elapsed, emergencyForceStopTimeout)
	}
	waitForPIDsDead(t, pids, 2*time.Second)

	select {
	case <-closeDone:
	case <-time.After(5 * time.Second):
		t.Fatal("ordinary teardown did not finish after E-Stop killed the tree")
	}
}
