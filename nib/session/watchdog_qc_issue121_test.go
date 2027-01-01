package session

import (
	"context"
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
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	harnessv2 "github.com/lonegunmanb/sofa/nib/sdk/go/harnessv2"
	"github.com/lonegunmanb/sofa/nib/harness/runtime"
	"github.com/lonegunmanb/sofa/nib/provider"
)

func buildIssue121LoopbackPlugin(t *testing.T) string {
	t.Helper()
	binName := "loopback"
	if goruntime.GOOS == "windows" {
		binName += ".exe"
	}
	outPath := filepath.Join(t.TempDir(), binName)
	cmd := exec.Command("go", "build", "-o", outPath, "github.com/lonegunmanb/sofa/nib/harness/runtime/testdata/loopbackplugin")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "build loopback plugin: %s", string(out))
	return outPath
}

func TestReopenDeadSessionAfterCrashRelaunchesAndCleansSocket_Issue121(t *testing.T) {
	if goruntime.GOOS == "windows" {
		t.Skip("Unix socket crash cleanup applies to Unix hosts")
	}
	pluginBin := buildIssue121LoopbackPlugin(t)
	tmpDir := t.TempDir()
	t.Setenv("TMPDIR", tmpDir) //nolint:tmgocheck // POSIX UDS socket watchdog test redirects os.TempDir via TMPDIR
	opener, err := runtime.NewHostSubprocessOpener(pluginBin, t.TempDir(), os.Environ(), runtime.OpenerOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = opener.Close() })

	sess, err := opener.Open(context.Background(), runtime.SessionConfig{SessionID: "before-crash"})
	require.NoError(t, err)
	require.Equal(t, "before-crash", sess.ID())
	unixAddr, ok := opener.Addr().(*net.UnixAddr)
	require.True(t, ok)
	oldSocket := unixAddr.Name
	oldPID := opener.ContainerID()
	pid, err := strconv.Atoi(oldPID)
	require.NoError(t, err)
	proc, err := os.FindProcess(pid)
	require.NoError(t, err)
	require.NoError(t, proc.Kill())
	require.Eventually(t, opener.Exited, 5*time.Second, 10*time.Millisecond)

	exec, err := NewRetryExecutor(provider.RetryPolicy{LifecycleRetries: 3, Interval: time.Millisecond})
	require.NoError(t, err)
	reopen := newSessionReopenerWithSummary(exec, opener, runtime.SessionConfig{}, func() string { return "" }, nil, nil)
	attempts := 0
	fresh, err := exec.reopenDeadSession(
		context.Background(),
		WatchdogTurnOptions{Reopen: reopen},
		sess,
		status.Error(codes.Unavailable, "dial unix old.sock: connect: connection refused"),
		&attempts,
	)
	require.NoError(t, err)
	require.NotNil(t, fresh)
	require.Equal(t, "before-crash", fresh.ID())
	require.Equal(t, 1, attempts)
	require.NotEqual(t, oldPID, opener.ContainerID())
	_, statErr := os.Lstat(oldSocket)
	require.ErrorIs(t, statErr, os.ErrNotExist, "crashed plugin Unix socket must be cleaned up")
}

type issue121InjectedHarnessServer struct {
	harnessv2.UnimplementedAgentHarnessServer
	mu     sync.Mutex
	opened []*harnessv2.OpenSessionRequest
}

func (s *issue121InjectedHarnessServer) GetCapabilities(context.Context, *harnessv2.GetCapabilitiesRequest) (*harnessv2.GetCapabilitiesResponse, error) {
	return &harnessv2.GetCapabilitiesResponse{
		HarnessName:     "issue121-injected",
		ProtocolVersion: 2,
		BuiltinTools: []*harnessv2.BuiltinToolSpec{{
			Name:               "bash",
			Category:           harnessv2.ToolCategory_TOOL_CATEGORY_EXEC,
			ExpectsStreamStart: true,
		}},
	}, nil
}

func (s *issue121InjectedHarnessServer) OpenSession(_ context.Context, req *harnessv2.OpenSessionRequest) (*harnessv2.OpenSessionResponse, error) {
	s.mu.Lock()
	s.opened = append(s.opened, req)
	s.mu.Unlock()
	id := req.GetSessionId()
	if id == "" {
		id = req.GetResumeSessionId()
	}
	return &harnessv2.OpenSessionResponse{SessionId: id, Resumed: req.GetResumeSessionId() != ""}, nil
}

func (s *issue121InjectedHarnessServer) ResumeSession(context.Context, *harnessv2.ResumeSessionRequest) (*harnessv2.ResumeSessionResponse, error) {
	return &harnessv2.ResumeSessionResponse{}, nil
}

func (s *issue121InjectedHarnessServer) CloseSession(context.Context, *harnessv2.CloseSessionRequest) (*harnessv2.CloseSessionResponse, error) {
	return &harnessv2.CloseSessionResponse{}, nil
}

func TestReopenDeadSessionInjectedConnectedClientKeepsOpenFallback_Issue121(t *testing.T) {
	fake := &issue121InjectedHarnessServer{}
	server := grpc.NewServer()
	harnessv2.RegisterAgentHarnessServer(server, fake)
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	go func() { _ = server.Serve(lis) }()
	t.Cleanup(server.Stop)

	conn, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	opener := runtime.NewGRPCClientOpener(harnessv2.NewAgentHarnessClient(conn))

	exec, err := NewRetryExecutor(provider.RetryPolicy{LifecycleRetries: 2, Interval: time.Millisecond})
	require.NoError(t, err)
	reopen := newSessionReopenerWithSummary(exec, opener, runtime.SessionConfig{}, func() string { return "" }, nil, nil)
	attempts := 0
	fresh, err := exec.reopenDeadSession(
		context.Background(),
		WatchdogTurnOptions{Reopen: reopen, MaxReopenAttempts: 2},
		newIssue121StallSession("injected"),
		status.Error(codes.Unavailable, "connection refused"),
		&attempts,
	)
	require.NoError(t, err)
	require.NotNil(t, fresh)
	require.Equal(t, "injected", fresh.ID())
	require.Equal(t, 1, attempts)
	fake.mu.Lock()
	defer fake.mu.Unlock()
	require.Len(t, fake.opened, 1)
	require.Equal(t, "injected", fake.opened[0].GetResumeSessionId())
}

type issue121WarningBlockSession struct {
	id            string
	mu            sync.Mutex
	turns         int
	abortCh       chan struct{}
	abortObserved chan struct{}
	abortOnce     sync.Once
}

func newIssue121WarningBlockSession(id string) *issue121WarningBlockSession {
	return &issue121WarningBlockSession{
		id:            id,
		abortCh:       make(chan struct{}),
		abortObserved: make(chan struct{}, 1),
	}
}

func (s *issue121WarningBlockSession) ID() string { return s.id }

func (s *issue121WarningBlockSession) RunTurn(ctx context.Context, _ string, _ func(runtime.Event)) (runtime.TurnSummary, error) {
	s.mu.Lock()
	turn := s.turns
	s.turns++
	s.mu.Unlock()
	if turn == 0 {
		select {
		case <-ctx.Done():
			return runtime.TurnSummary{}, ctx.Err()
		case <-s.abortCh:
			return runtime.TurnSummary{FinalContent: "aborted"}, nil
		}
	}
	return runtime.TurnSummary{FinalContent: "resumed"}, nil
}

func (s *issue121WarningBlockSession) Abort(context.Context) error {
	s.abortOnce.Do(func() {
		close(s.abortCh)
		s.abortObserved <- struct{}{}
	})
	return nil
}

func (s *issue121WarningBlockSession) Resume(context.Context) error { return nil }

func (s *issue121WarningBlockSession) ReadMCPResource(context.Context, string, string) ([]runtime.MCPResourceContent, error) {
	return nil, nil
}

func (s *issue121WarningBlockSession) Close(context.Context) error { return nil }

func TestStallWatchdogWarningBackpressureDoesNotBlockAbort_Issue121(t *testing.T) {
	sess := newIssue121WarningBlockSession("sess-warning-block")
	exec, err := NewRetryExecutor(provider.RetryPolicy{LifecycleRetries: 2, Interval: time.Millisecond})
	require.NoError(t, err)

	warnEntered := make(chan struct{}, 1)
	releaseWarn := make(chan struct{})
	var log issue121EventLog
	onEvent := func(ev runtime.Event) {
		if ev.Kind == runtime.EventSessionWarning && strings.Contains(ev.Text, "stall watchdog triggered") {
			select {
			case warnEntered <- struct{}{}:
			default:
			}
			<-releaseWarn
		}
		log.record(ev)
	}
	done := make(chan error, 1)
	go func() {
		_, runErr := exec.RunTurnWithRetryAndWatchdog(context.Background(), sess, "hello", WatchdogTurnOptions{
			StallTimeout:     30 * time.Millisecond,
			CheckInterval:    5 * time.Millisecond,
			AbortGracePeriod: 100 * time.Millisecond,
			OnEvent:          onEvent,
		})
		done <- runErr
	}()

	select {
	case <-warnEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("stall trigger warning never entered sink")
	}
	select {
	case <-sess.abortObserved:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("stall abort was blocked by warning sink backpressure")
	}
	close(releaseWarn)
	select {
	case runErr := <-done:
		require.NoError(t, runErr)
	case <-time.After(3 * time.Second):
		t.Fatal("recovery did not complete after warning sink released")
	}

	var warningTexts []string
	for _, ev := range log.snapshot() {
		if ev.Kind == runtime.EventSessionWarning {
			warningTexts = append(warningTexts, ev.Text)
		}
	}
	triggerIdx, recoveryIdx := -1, -1
	for i, text := range warningTexts {
		if strings.Contains(text, "stall watchdog triggered after") {
			triggerIdx = i
		}
		if strings.Contains(text, "recovering stalled turn") {
			recoveryIdx = i
		}
	}
	require.NotEqual(t, -1, triggerIdx, "trigger warning missing: %v", warningTexts)
	require.NotEqual(t, -1, recoveryIdx, "recovery warning missing: %v", warningTexts)
	require.Less(t, triggerIdx, recoveryIdx, "trigger warning must precede recovery warning")
}
