package git

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestMain intercepts the portable SSH helper process used by the Issue #168 real-Git
// regressions before the Go test framework emits anything on stdout that would corrupt the Git
// wire protocol.
func TestMain(m *testing.M) {
	if os.Getenv("SOFA_ISSUE168_SSH_HELPER") == "1" {
		os.Exit(issue168SSHHelperMain())
	}
	os.Exit(m.Run())
}

func issue168RealGitPath(t *testing.T) string {
	t.Helper()
	gitBin, err := exec.LookPath("git")
	require.NoError(t, err, "the real git CLI is required for Issue #168 transport regressions")
	return gitBin
}

func issue168RecordingAdapter(t *testing.T, gitBin string, maxAttempts int, sleeps *[]time.Duration, prepareAuth func(context.Context, string, AuthConfig) ([]string, error)) *CLIAdapter {
	t.Helper()
	return NewCLIAdapter(CLIAdapterOptions{
		GitBin:      gitBin,
		PrepareAuth: prepareAuth,
		RemoteRetry: RemoteRetryOptions{
			MaxAttempts:    maxAttempts,
			InitialBackoff: 2 * time.Second,
			MaxBackoff:     8 * time.Second,
			Jitter:         func(delay time.Duration) time.Duration { return delay },
			Sleep: func(_ context.Context, delay time.Duration) error {
				*sleeps = append(*sleeps, delay)
				return nil
			},
		},
	})
}

// TestIssue168RealGitHTTPStatusClassification pins QC-003 and QC-005 against the real git CLI:
// permanent HTTP statuses (410) fail after one request with zero backoff, retryable statuses
// (429 and 5xx) exhaust one bounded backoff sequence, and rejection words inside a quoted
// repository URL never override an explicit retryable HTTP status.
func TestIssue168RealGitHTTPStatusClassification(t *testing.T) {
	t.Parallel()
	gitBin := issue168RealGitPath(t)
	cases := []struct {
		name         string
		status       int
		repoPath     string
		wantRequests int32
		wantSleeps   []time.Duration
	}{
		{name: "http_410_permanent", status: http.StatusGone, repoPath: "/repo.git", wantRequests: 1},
		{name: "http_429_transient", status: http.StatusTooManyRequests, repoPath: "/repo.git", wantRequests: 3, wantSleeps: []time.Duration{2 * time.Second, 4 * time.Second}},
		{name: "http_503_transient", status: http.StatusServiceUnavailable, repoPath: "/repo.git", wantRequests: 3, wantSleeps: []time.Duration{2 * time.Second, 4 * time.Second}},
		{name: "http_503_repo_named_non_fast_forward", status: http.StatusServiceUnavailable, repoPath: "/non-fast-forward-demo.git", wantRequests: 3, wantSleeps: []time.Duration{2 * time.Second, 4 * time.Second}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var requests atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				requests.Add(1)
				w.WriteHeader(tc.status)
			}))
			defer srv.Close()

			var sleeps []time.Duration
			adapter := issue168RecordingAdapter(t, gitBin, 3, &sleeps, nil)
			_, err := adapter.ResolveBranchSHA(t.Context(), srv.URL+tc.repoPath, "main", AuthConfig{})
			require.Error(t, err)
			assert.Contains(t, err.Error(), strconv.Itoa(tc.status), "diagnostic must carry the real HTTP status")
			assert.Equal(t, tc.wantRequests, requests.Load(), "request count must match the configured retry budget")
			assert.Equal(t, tc.wantSleeps, sleeps, "backoff sequence must be bounded and absent for permanent statuses")
		})
	}
}

// TestIssue168RealGitHTTP503RecoversForNonFastForwardNamedRepo pins QC-005 end to end: the real
// git smart-HTTP transport retries a 503 for a repository path containing a rejection word and
// resolves the branch once the server recovers.
func TestIssue168RealGitHTTP503RecoversForNonFastForwardNamedRepo(t *testing.T) {
	t.Parallel()
	gitBin := issue168RealGitPath(t)
	root := t.TempDir()
	const repoName = "non-fast-forward-demo.git"
	bareDir, baseSHA := issue168InitBareRepoNamed(t, root, repoName)

	backend := issue168SmartHTTPBackend(t, root)
	var requests, failed, served atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) == 1 {
			failed.Add(1)
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		served.Add(1)
		backend.ServeHTTP(w, r)
	}))
	defer srv.Close()

	var sleeps []time.Duration
	adapter := issue168RecordingAdapter(t, gitBin, 3, &sleeps, nil)
	sha, err := adapter.ResolveBranchSHA(t.Context(), srv.URL+"/"+repoName, "main", AuthConfig{})
	require.NoError(t, err)
	assert.Equal(t, baseSHA, sha)
	assert.Equal(t, []time.Duration{2 * time.Second}, sleeps, "exactly one retry after the single 503")
	assert.Equal(t, int32(1), failed.Load(), "exactly one failed request")
	assert.GreaterOrEqual(t, served.Load(), int32(1), "the retry must reach the recovered backend")
	assert.DirExists(t, bareDir)
}

func issue168RunGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(sanitizedGitBaseEnv(os.Environ()), "GIT_TERMINAL_PROMPT=0")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git %v in %q failed: %s", args, dir, string(out))
	return strings.TrimSpace(string(out))
}

func issue168InitBareRepoWithBaseCommit(t *testing.T) (bareDir, seedDir, baseSHA string) {
	t.Helper()
	root := t.TempDir()
	bareDir = filepath.Join(root, "remote.git")
	seedDir = filepath.Join(root, "seed")
	issue168RunGit(t, root, "init", "--bare", bareDir)
	require.NoError(t, os.MkdirAll(seedDir, 0o755))
	issue168RunGit(t, seedDir, "init")
	issue168RunGit(t, seedDir, "config", "user.name", "seed")
	issue168RunGit(t, seedDir, "config", "user.email", "seed@sofa.local")
	issue168RunGit(t, seedDir, "config", "commit.gpgsign", "false")
	issue168RunGit(t, seedDir, "config", "core.autocrlf", "false")
	require.NoError(t, os.WriteFile(filepath.Join(seedDir, "README.md"), []byte("base\n"), 0o644))
	issue168RunGit(t, seedDir, "add", "-A")
	issue168RunGit(t, seedDir, "commit", "-m", "initial")
	issue168RunGit(t, seedDir, "branch", "-M", "main")
	issue168RunGit(t, seedDir, "push", bareDir, "HEAD:refs/heads/main")
	return bareDir, seedDir, issue168RunGit(t, seedDir, "rev-parse", "HEAD")
}

func issue168InitBareRepoNamed(t *testing.T, root, repoName string) (bareDir, baseSHA string) {
	t.Helper()
	bareDir = filepath.Join(root, repoName)
	issue168RunGit(t, root, "init", "--bare", bareDir)
	seedDir := t.TempDir()
	issue168RunGit(t, seedDir, "init")
	issue168RunGit(t, seedDir, "config", "user.name", "issue168")
	issue168RunGit(t, seedDir, "config", "user.email", "issue168@sofa.local")
	issue168RunGit(t, seedDir, "config", "commit.gpgsign", "false")
	issue168RunGit(t, seedDir, "config", "core.autocrlf", "false")
	require.NoError(t, os.WriteFile(filepath.Join(seedDir, "README.md"), []byte("issue168\n"), 0o644))
	issue168RunGit(t, seedDir, "add", "-A")
	issue168RunGit(t, seedDir, "commit", "-m", "initial")
	issue168RunGit(t, seedDir, "branch", "-M", "main")
	issue168RunGit(t, seedDir, "push", bareDir, "HEAD:refs/heads/main")
	return bareDir, issue168RunGit(t, seedDir, "rev-parse", "HEAD")
}

func issue168SmartHTTPBackend(t *testing.T, projectRoot string) *cgi.Handler {
	t.Helper()
	execPath := issue168RunGit(t, projectRoot, "--exec-path")
	backendPath := filepath.Join(execPath, "git-http-backend")
	if runtime.GOOS == "windows" {
		if _, err := os.Stat(backendPath + ".exe"); err == nil {
			backendPath += ".exe"
		}
	}
	_, statErr := os.Stat(backendPath)
	require.NoError(t, statErr, "git-http-backend is required for the smart HTTP regression")
	return &cgi.Handler{
		Path: backendPath,
		Dir:  projectRoot,
		Env: []string{
			"GIT_PROJECT_ROOT=" + projectRoot,
			"GIT_HTTP_EXPORT_ALL=1",
			"REMOTE_USER=issue168",
			"REMOTE_ADDR=127.0.0.1",
		},
	}
}

// TestIssue168RealGitSSHConnectionRefusedRetries pins QC-004 with the real git CLI and an actual
// closed loopback port: the SSH listener outage diagnostic must be retried within the configured
// budget. It prefers the host OpenSSH client and falls back to the portable SSH helper, which
// dials the same real closed loopback port, when OpenSSH is not installed.
func TestIssue168RealGitSSHConnectionRefusedRetries(t *testing.T) {
	t.Parallel()
	gitBin := issue168RealGitPath(t)
	port := issue168ClosedLoopbackPort(t)
	var sleeps []time.Duration
	var prepareAuth func(context.Context, string, AuthConfig) ([]string, error)
	sshRef := "issue168-key"
	auth := AuthConfig{}
	if _, err := exec.LookPath("ssh"); err != nil {
		trace := filepath.Join(t.TempDir(), "ssh-trace")
		prepareAuth = func(context.Context, string, AuthConfig) ([]string, error) {
			return []string{
				"GIT_SSH_COMMAND=" + strconv.Quote(os.Args[0]),
				"SOFA_ISSUE168_SSH_HELPER=1",
				"SOFA_ISSUE168_SSH_MODE=recover",
				"SOFA_ISSUE168_SSH_PORT=" + strconv.Itoa(port),
				"SOFA_ISSUE168_SSH_TRACE=" + trace,
			}, nil
		}
		auth.SSHKeyRef = &sshRef
	}
	adapter := issue168RecordingAdapter(t, gitBin, 3, &sleeps, prepareAuth)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	repoURL := fmt.Sprintf("ssh://git@127.0.0.1:%d/repo.git", port)
	_, err := adapter.ResolveBranchSHA(ctx, repoURL, "main", auth)
	require.Error(t, err)
	assert.Contains(t, strings.ToLower(err.Error()), "connection refused")
	assert.Equal(t, []time.Duration{2 * time.Second, 4 * time.Second}, sleeps)
}

func issue168ClosedLoopbackPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := ln.Addr().(*net.TCPAddr).Port
	require.NoError(t, ln.Close())
	return port
}

// TestIssue168RealGitHTTPConnectionRefusedRecovers pins QC-009 with real git: libcurl reports a
// TCP refusal against an HTTPS/HTTP remote as "Failed to connect ... Could not connect to
// server". That transport diagnostic must consume exactly one retry and succeed once the HTTP
// listener comes up, while HTTP 410 and permanent TLS/auth failures still fail without sleeping.
func TestIssue168RealGitHTTPConnectionRefusedRecovers(t *testing.T) {
	t.Parallel()
	gitBin := issue168RealGitPath(t)
	root := t.TempDir()
	bareDir, baseSHA := issue168InitBareRepoNamed(t, root, "repo.git")
	port := issue168ClosedLoopbackPort(t)
	backend := issue168SmartHTTPBackend(t, root)

	var srv *http.Server
	var listener net.Listener
	t.Cleanup(func() {
		if srv != nil {
			_ = srv.Close()
		}
		if listener != nil {
			_ = listener.Close()
		}
	})
	var sleeps []time.Duration
	adapter := issue168RecordingAdapter(t, gitBin, 3, &sleeps, nil)
	adapter.remoteRetry.Sleep = func(ctx context.Context, delay time.Duration) error {
		sleeps = append(sleeps, delay)
		ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
		if err != nil {
			return err
		}
		listener = ln
		srv = &http.Server{Handler: backend}
		go func() { _ = srv.Serve(ln) }()
		return ctx.Err()
	}

	sha, err := adapter.ResolveBranchSHA(t.Context(), fmt.Sprintf("http://127.0.0.1:%d/repo.git", port), "main", AuthConfig{})
	require.NoError(t, err)
	assert.Equal(t, baseSHA, sha)
	assert.Equal(t, []time.Duration{2 * time.Second}, sleeps,
		"a real libcurl connection refusal must consume exactly one retry before the listener recovers")
	assert.DirExists(t, bareDir)
}

// TestIssue168RealGitSSHRecoversAfterConnectionRefused proves the retry succeeds once the SSH
// service returns: the first attempt observes a real closed TCP listener, the backoff hook starts
// the listener, and the retry completes git-upload-pack over the recovered connection.
func TestIssue168RealGitSSHRecoversAfterConnectionRefused(t *testing.T) {
	t.Parallel()
	gitBin := issue168RealGitPath(t)
	root := t.TempDir()
	bareDir, baseSHA := issue168InitBareRepoNamed(t, root, "repo.git")
	port := issue168ClosedLoopbackPort(t)
	trace := filepath.Join(t.TempDir(), "ssh-trace")

	var listener net.Listener
	t.Cleanup(func() {
		if listener != nil {
			_ = listener.Close()
		}
	})
	var sleeps []time.Duration
	adapter := issue168RecordingAdapter(t, gitBin, 3, &sleeps, func(context.Context, string, AuthConfig) ([]string, error) {
		return []string{
			"GIT_SSH_COMMAND=" + strconv.Quote(os.Args[0]),
			"SOFA_ISSUE168_SSH_HELPER=1",
			"SOFA_ISSUE168_SSH_MODE=recover",
			"SOFA_ISSUE168_SSH_PORT=" + strconv.Itoa(port),
			"SOFA_ISSUE168_SSH_TRACE=" + trace,
		}, nil
	})
	sshRef := "issue168-key"
	adapter.remoteRetry.Sleep = func(ctx context.Context, delay time.Duration) error {
		sleeps = append(sleeps, delay)
		ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
		if err != nil {
			return err
		}
		listener = ln
		go issue168ServeUploadPack(gitBin, bareDir, ln)
		return ctx.Err()
	}

	sha, err := adapter.ResolveBranchSHA(t.Context(), fmt.Sprintf("ssh://git@127.0.0.1:%d/repo.git", port), "main", AuthConfig{SSHKeyRef: &sshRef})
	require.NoError(t, err)
	assert.Equal(t, baseSHA, sha)
	assert.Equal(t, []time.Duration{2 * time.Second}, sleeps)
	invocations, readErr := os.ReadFile(trace)
	require.NoError(t, readErr)
	assert.Len(t, strings.Fields(string(invocations)), 2, "first attempt refused, second attempt succeeded")
}

func issue168ServeUploadPack(gitBin, bareDir string, ln net.Listener) {
	conn, err := ln.Accept()
	if err != nil {
		return
	}
	defer func() { _ = conn.Close() }()
	cmd := exec.Command(gitBin, "upload-pack", bareDir)
	cmd.Stdin = conn
	cmd.Stdout = conn
	cmd.Stderr = io.Discard
	_ = cmd.Run()
}

// TestIssue168RealGitSSHPermanentFailuresFailOnce pins QC-004's permanent SSH cases: host key
// verification and public-key authentication failures return immediately without backoff.
func TestIssue168RealGitSSHPermanentFailuresFailOnce(t *testing.T) {
	t.Parallel()
	gitBin := issue168RealGitPath(t)
	for _, mode := range []string{"hostkey", "auth"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			trace := filepath.Join(t.TempDir(), "ssh-trace")
			var sleeps []time.Duration
			adapter := issue168RecordingAdapter(t, gitBin, 3, &sleeps, func(context.Context, string, AuthConfig) ([]string, error) {
				return []string{
					"GIT_SSH_COMMAND=" + strconv.Quote(os.Args[0]),
					"SOFA_ISSUE168_SSH_HELPER=1",
					"SOFA_ISSUE168_SSH_MODE=" + mode,
					"SOFA_ISSUE168_SSH_PORT=22",
					"SOFA_ISSUE168_SSH_TRACE=" + trace,
				}, nil
			})
			sshRef := "issue168-key"
			_, err := adapter.ResolveBranchSHA(t.Context(), "ssh://git@example.test/repo.git", "main", AuthConfig{SSHKeyRef: &sshRef})
			require.Error(t, err)
			assert.Empty(t, sleeps, "permanent SSH failures must not sleep or retry")
			raw, readErr := os.ReadFile(trace)
			require.NoError(t, readErr)
			assert.Len(t, strings.Fields(string(raw)), 1, "permanent SSH failures must run exactly one attempt")
		})
	}
}

// TestIssue168RealGitNonFastForwardAndStaleLeaseFailOnce pins QC-005 for real push rejections.
func TestIssue168RealGitNonFastForwardAndStaleLeaseFailOnce(t *testing.T) {
	t.Parallel()
	gitBin := issue168RealGitPath(t)
	bareDir, seedDir, baseSHA := issue168InitBareRepoWithBaseCommit(t)

	issue168RunGit(t, seedDir, "checkout", "-B", "work")
	require.NoError(t, os.WriteFile(filepath.Join(seedDir, "work.txt"), []byte("local\n"), 0o644))
	issue168RunGit(t, seedDir, "add", "-A")
	issue168RunGit(t, seedDir, "commit", "-m", "local work")
	localSHA := issue168RunGit(t, seedDir, "rev-parse", "HEAD")

	otherDir := filepath.Join(t.TempDir(), "other")
	issue168RunGit(t, filepath.Dir(otherDir), "clone", bareDir, otherDir)
	issue168RunGit(t, otherDir, "checkout", "-B", "main", "origin/main")
	issue168RunGit(t, otherDir, "config", "user.name", "other")
	issue168RunGit(t, otherDir, "config", "user.email", "other@sofa.local")
	require.NoError(t, os.WriteFile(filepath.Join(otherDir, "remote.txt"), []byte("remote\n"), 0o644))
	issue168RunGit(t, otherDir, "add", "-A")
	issue168RunGit(t, otherDir, "commit", "-m", "remote work")
	issue168RunGit(t, otherDir, "push", "origin", "HEAD:refs/heads/main")
	issue168RunGit(t, seedDir, "fetch", bareDir, "main")

	var sleeps []time.Duration
	adapter := issue168RecordingAdapter(t, gitBin, 4, &sleeps, nil)

	err := adapter.PushCommit(t.Context(), seedDir, bareDir, "main", localSHA, "", AuthConfig{})
	require.Error(t, err)
	assert.Contains(t, strings.ToLower(err.Error()), "non-fast-forward")
	assert.Empty(t, sleeps, "a real non-fast-forward rejection must fail once")

	err = adapter.PushCommit(t.Context(), seedDir, bareDir, "main", localSHA, baseSHA, AuthConfig{})
	require.Error(t, err)
	assert.Contains(t, strings.ToLower(err.Error()), "stale info")
	assert.Empty(t, sleeps, "a real stale lease rejection must fail once")
}

func issue168SSHHelperMain() int {
	for _, arg := range os.Args[1:] {
		if arg == "-G" {
			// Git probes `ssh -G` to classify the SSH variant; a zero exit selects OpenSSH.
			return 0
		}
	}
	mode := os.Getenv("SOFA_ISSUE168_SSH_MODE")
	if trace := os.Getenv("SOFA_ISSUE168_SSH_TRACE"); trace != "" {
		if f, err := os.OpenFile(trace, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600); err == nil {
			_, _ = f.WriteString(mode + "\n")
			_ = f.Close()
		}
	}
	switch mode {
	case "hostkey":
		fmt.Fprintln(os.Stderr, "Host key verification failed.")
		return 255
	case "auth":
		fmt.Fprintln(os.Stderr, "git@example.test: Permission denied (publickey).")
		return 255
	}
	port := os.Getenv("SOFA_ISSUE168_SSH_PORT")
	conn, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", port), 2*time.Second)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ssh: connect to host 127.0.0.1 port %s: Connection refused\n", port)
		return 255
	}
	defer func() { _ = conn.Close() }()
	go func() {
		_, _ = io.Copy(conn, os.Stdin)
		if tcp, ok := conn.(*net.TCPConn); ok {
			_ = tcp.CloseWrite()
		}
	}()
	_, _ = io.Copy(os.Stdout, conn)
	return 0
}
