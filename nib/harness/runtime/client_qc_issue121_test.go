package runtime

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestGRPCClientOpenerCrashRelaunchRemovesOwnedSocket_Issue121(t *testing.T) {
	if goruntime.GOOS == "windows" {
		t.Skip("host go-plugin listens on TCP on Windows, not Unix sockets")
	}
	pluginBin := buildRelaunchLoopbackPlugin(t)
	tmpDir := t.TempDir()
	t.Setenv("TMPDIR", tmpDir) //nolint:tmgocheck // POSIX UDS socket watchdog test redirects os.TempDir via TMPDIR
	opener, err := NewHostSubprocessOpener(pluginBin, t.TempDir(), os.Environ(), OpenerOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = opener.Close() })

	sess, err := opener.Open(context.Background(), SessionConfig{SessionID: "crash-session"})
	require.NoError(t, err)
	require.NoError(t, sess.Close(context.Background()))

	addr, ok := opener.Addr().(*net.UnixAddr)
	require.True(t, ok, "host plugin must listen on a Unix socket")
	oldSocket := addr.Name
	oldPID := opener.ContainerID()
	require.NotEmpty(t, oldPID)
	pid, err := strconv.Atoi(oldPID)
	require.NoError(t, err)
	proc, err := os.FindProcess(pid)
	require.NoError(t, err)
	require.NoError(t, proc.Kill())
	require.Eventually(t, opener.Exited, 5*time.Second, 10*time.Millisecond)

	require.NoError(t, opener.Relaunch(context.Background()))
	require.NotEqual(t, oldPID, opener.ContainerID())
	_, statErr := os.Lstat(oldSocket)
	require.ErrorIs(t, statErr, os.ErrNotExist, "crashed plugin Unix socket must be cleaned up")
}

type issue121OpenResult struct {
	sess Session
	err  error
}

func TestGRPCClientOpenerOverlappingStaleFailuresKeepReplacement_Issue121(t *testing.T) {
	t.Parallel()
	pluginBin := buildRelaunchLoopbackPlugin(t)
	mu := sync.Mutex{}
	next := 0
	entered := make(chan int, 4)
	release := map[int]chan error{
		0: make(chan error, 1),
		1: make(chan error, 1),
	}
	interceptor := func(
		ctx context.Context,
		method string,
		req, reply any,
		cc *grpc.ClientConn,
		invoker grpc.UnaryInvoker,
		opts ...grpc.CallOption,
	) error {
		if !strings.HasSuffix(method, "/OpenSession") {
			return invoker(ctx, method, req, reply, cc, opts...)
		}
		mu.Lock()
		n := next
		next++
		mu.Unlock()
		entered <- n
		if ch, ok := release[n]; ok {
			if err := <-ch; err != nil {
				return err
			}
		}
		return invoker(ctx, method, req, reply, cc, opts...)
	}
	cfg := baseClientConfig(OpenerOptions{StartTimeout: 15 * time.Second})
	cfg.Cmd = exec.CommandContext(context.Background(), pluginBin)
	cfg.Cmd.Env = os.Environ()
	cfg.GRPCDialOptions = append(cfg.GRPCDialOptions, grpc.WithChainUnaryInterceptor(interceptor))
	opener, err := newOpenerFromClientConfig(cfg, false)
	require.NoError(t, err)
	t.Cleanup(func() { _ = opener.Close() })

	oldPID := opener.ContainerID()
	results := make(chan issue121OpenResult, 2)
	for _, sessionID := range []string{"stale-a", "stale-b"} {
		go func(id string) {
			sess, openErr := opener.Open(context.Background(), SessionConfig{SessionID: id})
			results <- issue121OpenResult{sess: sess, err: openErr}
		}(sessionID)
	}
	<-entered
	<-entered

	pid, err := strconv.Atoi(oldPID)
	require.NoError(t, err)
	proc, err := os.FindProcess(pid)
	require.NoError(t, err)
	require.NoError(t, proc.Kill())
	require.Eventually(t, opener.Exited, 5*time.Second, 10*time.Millisecond)

	release[0] <- status.Error(codes.Unavailable, "connection refused")
	first := <-results
	require.NoError(t, first.err)
	require.NotNil(t, first.sess)
	newPID := opener.ContainerID()
	require.NotEqual(t, oldPID, newPID)
	require.NoError(t, first.sess.Resume(context.Background()))

	release[1] <- status.Error(codes.Unavailable, "connection refused")
	second := <-results
	require.NoError(t, second.err)
	require.NotNil(t, second.sess)
	require.Equal(t, newPID, opener.ContainerID(), "stale failure must not replace the fresh plugin")
	require.NoError(t, first.sess.Resume(context.Background()), "first recovered session must stay usable")
}

func TestGRPCClientOpenerRelaunchCancellationDuringHandshake_Issue121(t *testing.T) {
	t.Parallel()
	pluginBin := buildRelaunchLoopbackPlugin(t)
	dir := t.TempDir()
	countFile := filepath.Join(dir, "launch-count")
	marker := filepath.Join(dir, "second-pid")
	baseEnv := append(os.Environ(),
		"SOFA_LOOPBACK_HANG_ON_LAUNCH_FILE="+countFile,
		"SOFA_LOOPBACK_PID_MARKER="+marker,
	)
	opener, err := NewHostSubprocessOpener(pluginBin, t.TempDir(), baseEnv, OpenerOptions{
		StartTimeout: 10 * time.Second,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = opener.Close() })

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- opener.Relaunch(ctx) }()
	require.Eventually(t, func() bool {
		_, statErr := os.Stat(marker)
		return statErr == nil
	}, 5*time.Second, 10*time.Millisecond, "second launch must reach handshake hang")
	raw, err := os.ReadFile(marker)
	require.NoError(t, err)
	childPID, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	require.NoError(t, err)

	cancel()
	select {
	case relaunchErr := <-done:
		require.ErrorIs(t, relaunchErr, context.Canceled)
	case <-time.After(500 * time.Millisecond):
		t.Fatal("Relaunch did not honor cancellation promptly during plugin handshake")
	}
	if goruntime.GOOS == "linux" {
		require.Eventually(t, func() bool {
			_, statErr := os.Stat(fmt.Sprintf("/proc/%d", childPID))
			return errors.Is(statErr, os.ErrNotExist)
		}, 3*time.Second, 20*time.Millisecond, "abandoned handshake child must exit")
	}

	require.NoError(t, os.Remove(countFile))
	require.NoError(t, opener.Relaunch(context.Background()))
	caps, err := opener.Capabilities(context.Background())
	require.NoError(t, err)
	require.Equal(t, "loopback", caps.HarnessName)
}

func TestGRPCClientOpenerPermanentOpenErrorKeepsHealthyPlugin_Issue121(t *testing.T) {
	t.Parallel()
	pluginBin := buildRelaunchLoopbackPlugin(t)
	opener, err := NewLocalSubprocessOpener(pluginBin)
	require.NoError(t, err)
	t.Cleanup(func() { _ = opener.Close() })

	valid, err := opener.Open(context.Background(), SessionConfig{SessionID: "valid"})
	require.NoError(t, err)
	pid := opener.ContainerID()

	_, err = opener.Open(context.Background(), SessionConfig{SessionID: "invalid"})
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	require.Equal(t, pid, opener.ContainerID(), "permanent status error must not restart healthy plugin")
	require.False(t, opener.Exited())
	require.NoError(t, valid.Resume(context.Background()), "existing session must remain usable")
}
