package worker

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/nib/worker/executor"
	"github.com/stretchr/testify/require"
)

const (
	helperTestName   = "fixture-helper"
	helperTestSecret = `synthetic-299a-"stdin-only"`
	helperTestLimit  = 64 * 1024
	helperCapPrefix  = "fixture-canary-across-cap:"
	helperCapSecret  = helperCapPrefix + "synthetic-tail"
	helperWatchdog   = 8 * time.Second
)

// TestMain also dispatches the real subprocesses used by the wire tests.
func TestMain(m *testing.M) {
	if len(os.Args) >= 2 && os.Args[1] == "host-helper" {
		if marker := os.Getenv("SOFA_299A_LAUNCH_MARKER"); marker != "" {
			if err := os.WriteFile(marker, []byte("launched"), 0o600); err != nil {
				os.Exit(2)
			}
		}
		if observer := os.Getenv("SOFA_299A_PRE_STDIN_OBSERVER"); observer != "" {
			os.Exit(servePreStdinHostHelperFixture(observer))
		}
		os.Exit(serveHostHelperFixture())
	}
	if len(os.Args) == 3 {
		switch os.Args[1] {
		case "299a-fixture-middle":
			os.Exit(runHostHelperFixtureChild("299a-fixture-leaf", os.Args[2], nil))
		case "299a-fixture-leaf":
			os.Exit(runHostHelperFixtureLeaf(os.Args[2]))
		}
	}
	os.Exit(m.Run())
}

type hostHelperFixtureRequest struct {
	Helper      string            `json:"helper"`
	SecretName  string            `json:"secret_name"`
	SecretScope string            `json:"secret_scope"`
	Secret      string            `json:"secret"`
	Parameters  map[string]string `json:"parameters"`
}

func serveHostHelperFixture() int {
	in := bufio.NewReader(os.Stdin)
	line, err := in.ReadBytes('\n')
	var req hostHelperFixtureRequest
	if err != nil || json.Unmarshal(line, &req) != nil || !hostHelperFixtureRequestOK(req) {
		_, _ = fmt.Fprintln(os.Stderr, "fixture: incorrect argv, env, or stdin")
		return 2
	}
	p := req.Parameters
	switch p["mode"] {
	case "leader-exit-on-prepare":
		if err := spawnHostHelperFixtureLeaf(p["observer"]); err != nil {
			return 2
		}
		return 0
	case "leader-exit-on-cleanup":
		if err := spawnHostHelperFixtureLeaf(p["observer"]); err != nil {
			return 2
		}
		writeHostHelperFixtureEnv([]string{"SOFA_FIXTURE_READY=1"}, "")
		return 0
	case "null-response":
		_, _ = io.WriteString(os.Stdout, "null\n")
		return 0
	case "empty-object-response":
		_, _ = io.WriteString(os.Stdout, "{}\n")
		return 0
	case "stall-on-prepare":
		return runHostHelperFixtureChild("299a-fixture-middle", p["observer"], nil)
	case "stall-on-cleanup":
		return runHostHelperFixtureChild("299a-fixture-middle", p["observer"], func() {
			writeHostHelperFixtureEnv([]string{"SOFA_FIXTURE_READY=1"}, "")
		})
	case "stderr":
		_, _ = fmt.Fprint(os.Stderr, "fixture-diagnostic:", req.Secret, strings.Repeat("x", helperTestLimit), "fixture-beyond-cap")
		return 3
	case "stderr-crossing-cap":
		_, _ = io.WriteString(os.Stderr, strings.Repeat("x", helperTestLimit-len(helperCapPrefix)))
		_, _ = io.WriteString(os.Stderr, req.Secret)
		return 3
	case "rollback", "unterminated-stdout":
		return serveObservedHostHelper(in, p)
	case "protocol-error":
		writeHostHelperFixtureEnv([]string{"SOFA_FIXTURE_READY=1"}, "fixture error: "+req.Secret)
		return 0
	case "malformed":
		_, _ = fmt.Fprintln(os.Stdout, "not JSON: "+req.Secret)
		return 0
	}
	return serveHostHelperFixtureReply(in, p)
}

func servePreStdinHostHelperFixture(observer string) int {
	self, err := os.Executable()
	if err != nil {
		return 2
	}
	child := exec.Command(self, "299a-fixture-leaf", observer)
	child.Stdout = os.Stdout
	if err := child.Start(); err != nil {
		return 2
	}
	in := bufio.NewReader(os.Stdin)
	line, err := in.ReadBytes('\n')
	var req hostHelperFixtureRequest
	if err != nil || json.Unmarshal(line, &req) != nil || req.Helper != helperTestName {
		return 2
	}
	writeHostHelperFixtureEnv([]string{"SOFA_FIXTURE_PRE_STDIN=1"}, "")
	if _, err := io.Copy(io.Discard, in); err != nil {
		return 4
	}
	return 0
}

func spawnHostHelperFixtureLeaf(address string) error {
	self, err := os.Executable()
	if err != nil {
		return err
	}
	child := exec.Command(self, "299a-fixture-leaf", address)
	child.Stdout = os.Stdout
	return child.Start()
}

func hostHelperFixtureRequestOK(req hostHelperFixtureRequest) bool {
	secret := hostHelperFixtureSecret(req.Parameters["mode"])
	containsSecret := func(s string) bool { return strings.Contains(s, secret) }
	return req.Helper == req.Parameters["expected-helper"] && slices.Equal(os.Args[1:], []string{"host-helper", req.Helper}) &&
		!slices.ContainsFunc(os.Args, containsSecret) && !slices.ContainsFunc(os.Environ(), containsSecret) &&
		req.SecretName == "fixture-secret" && req.SecretScope == "fixture-scope" &&
		req.Secret == secret && req.Parameters["opaque"] == "line\n\"café=1"
}

func hostHelperFixtureSecret(mode string) string {
	if mode == "stderr-crossing-cap" {
		return helperCapSecret
	}
	return helperTestSecret
}

func serveObservedHostHelper(in io.Reader, p map[string]string) int {
	conn, err := connectHostHelperFixture(p["observer"], "helper ready\n")
	if err != nil {
		return 2
	}
	// The observer can release a stuck fixture on failure, even if stdout is blocked.
	go func() {
		_, _ = io.Copy(io.Discard, conn)
		os.Exit(4)
	}()
	if p["mode"] == "unterminated-stdout" {
		// Leave a benign JSON prefix incomplete, even beyond 64 KiB.
		_, _ = io.WriteString(os.Stdout, `{"env":["FIXTURE=`+strings.Repeat("x", helperTestLimit+1))
		// Keep stdout open even if the adapter closes stdin.
		select {}
	}
	writeHostHelperFixtureEnv([]string{"SOFA_FIXTURE_SAFE=1", "FIXTURE_NO_EQUALS"}, "")
	extra, err := io.Copy(io.Discard, in)
	if err != nil || extra != 0 {
		return 4
	}
	return 0
}

func serveHostHelperFixtureReply(in io.Reader, p map[string]string) int {
	env := []string{p["entry"]}
	if p["entry"] == "" {
		env[0] = "SOFA_FIXTURE_READY=left=right"
	}
	if p["reject-entry"] == "true" {
		env = append([]string{"SOFA_FIXTURE_SAFE=1"}, env...)
	}
	writeHostHelperFixtureEnv(env, "")
	if marker := p["eof-marker"]; marker != "" {
		extra, err := io.Copy(io.Discard, in)
		if err != nil || extra != 0 || os.WriteFile(marker, []byte("stdin EOF"), 0o600) != nil {
			return 4
		}
	}
	return 0
}

func writeHostHelperFixtureEnv(env []string, message string) {
	_ = json.NewEncoder(os.Stdout).Encode(map[string]any{"env": env, "error": message})
}

// The helper and intermediate wait without reading stdin; only the leaf
// owns the connection used by the tests to observe its survival.
func runHostHelperFixtureChild(mode, address string, started func()) int {
	self, err := os.Executable()
	if err != nil {
		return 2
	}
	child := exec.Command(self, mode, address)
	if err := child.Start(); err != nil {
		return 2
	}
	if started != nil {
		started()
	}
	_ = child.Wait()
	return 0
}

func runHostHelperFixtureLeaf(address string) int {
	conn, err := connectHostHelperFixture(address, "grandchild ready\n")
	if err != nil {
		return 2
	}
	defer func() { _ = conn.Close() }()
	_, _ = io.Copy(io.Discard, conn)
	return 0
}

func connectHostHelperFixture(address, handshake string) (net.Conn, error) {
	conn, err := net.DialTimeout("tcp", address, 5*time.Second)
	if err != nil {
		return nil, err
	}
	if _, err := io.WriteString(conn, handshake); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return conn, nil
}

func hostHelperFixture(t *testing.T, mode string) (*ExternalHostHelper, executor.HostHelperRequest) {
	t.Helper()
	binary, err := os.Executable()
	require.NoError(t, err)
	return &ExternalHostHelper{Binary: binary}, executor.HostHelperRequest{
		Helper: helperTestName, SecretName: "fixture-secret", SecretScope: "fixture-scope",
		Parameters: map[string]string{
			"mode": mode, "expected-helper": helperTestName, "opaque": "line\n\"café=1",
		},
	}
}

func TestExternalHostHelperPrepareAndCleanup(t *testing.T) {
	helper, req := hostHelperFixture(t, "")
	const source = "SOFA_299A_HOST_SECRET_SOURCE"
	t.Setenv(source, helperTestSecret)
	req.Helper = strings.Repeat("a", 63) + "-"
	req.Parameters["expected-helper"] = req.Helper
	marker := filepath.Join(t.TempDir(), "stdin-eof")
	req.Parameters["eof-marker"] = marker
	_, err := os.Stat(marker)
	require.ErrorIs(t, err, os.ErrNotExist)

	ctx, cancel := context.WithCancel(t.Context())
	result, cleanup, err := helper.Prepare(ctx, req, os.Getenv(source))
	defer cancel()
	if cleanup != nil {
		cleanup = sync.OnceFunc(cleanup)
		t.Cleanup(cleanup)
	}
	require.NoError(t, err)
	require.Equal(t, []string{"SOFA_FIXTURE_READY=left=right"}, result.Env)
	require.NotNil(t, cleanup)
	_, err = os.Stat(marker)
	require.ErrorIs(t, err, os.ErrNotExist, "Prepare closed stdin before Cleanup")
	cancel() // The preparation context ends before the returned cleanup runs.
	cleanup()
	contents, err := os.ReadFile(marker)
	require.NoError(t, err, "Cleanup must wait for the helper to observe EOF")
	require.Equal(t, "stdin EOF", string(contents))
}

func TestExternalHostHelperAdversarial(t *testing.T) {
	// Probe 1: TestExternalHostHelperPrepareAndCleanup ends the request context before cleanup.
	// Probe 2: stdout size boundary and separate stderr cap.
	// Probe 3: TestExternalHostHelperTimeoutKillsGrandchild uses a live OS connection as the oracle.
	// Probe 4: invalid names must not start a process; rejected results provide no environment.
	// Probe 5: the fixture checks actual argv, environment, and a single JSON request on stdin.
	t.Run("invalid names never launch", testExternalHelperInvalidNames)
	t.Run("dangerous env", testExternalHelperEnvRejection)
	t.Run("rejected response rolls back", testExternalHelperRejectedResponseRollback)
	t.Run("stdout limit", testExternalHelperStdoutLimit)
	t.Run("stderr capture limit", testExternalHelperStderrCapture)
	t.Run("redacted errors", testExternalHelperRedaction)
}

func testExternalHelperInvalidNames(t *testing.T) {
	for _, name := range []string{"", "-option", "UPPER", "../helper", "two args", "a_b", "helper\n", strings.Repeat("a", 65)} {
		t.Run(fmt.Sprintf("%q", name), func(t *testing.T) {
			helper, req := hostHelperFixture(t, "")
			req.Helper = name
			req.Parameters["expected-helper"] = name
			marker := filepath.Join(t.TempDir(), "process-started")
			t.Setenv("SOFA_299A_LAUNCH_MARKER", marker)
			_ = expectExternalHelperFailure(t, helper, req)
			_, err := os.Stat(marker)
			require.ErrorIs(t, err, os.ErrNotExist, "invalid name must be rejected before exec")
		})
	}
}

func testExternalHelperEnvRejection(t *testing.T) {
	entries := []string{
		"LD_PRELOAD=fixture", "LD_LIBRARY_PATH=fixture", "PATH=fixture",
		"DYLD_INSERT_LIBRARIES=fixture", "DYLD_LIBRARY_PATH=fixture", "DYLD_FRAMEWORK_PATH=fixture", "IFS=fixture",
		"BASH_ENV=fixture", "FIXTURE=before\x00after", "FIXTURE\x00_KEY=value", "FIXTURE_NO_EQUALS",
	}
	if runtime.GOOS == "windows" {
		entries = append(entries, "Path=fixture")
	}
	for _, entry := range entries {
		t.Run(fmt.Sprintf("%q", entry), func(t *testing.T) {
			helper, req := hostHelperFixture(t, "")
			req.Parameters["entry"] = entry
			req.Parameters["reject-entry"] = "true"
			_ = expectExternalHelperFailure(t, helper, req)
		})
	}
}

func testExternalHelperStdoutLimit(t *testing.T) {
	t.Run("exactly 64 KiB on wire", func(t *testing.T) {
		const frameOverhead = len(`{"env":[""],"error":""}`) + 1
		const prefix = "FIXTURE="
		helper, req := hostHelperFixture(t, "")
		entry := prefix + strings.Repeat("x", helperTestLimit-frameOverhead-len(prefix))
		req.Parameters["entry"] = entry
		result, cleanup, err := helper.Prepare(t.Context(), req, helperTestSecret)
		if cleanup != nil {
			t.Cleanup(cleanup)
		}
		require.NoError(t, err)
		require.Len(t, result.Env, 1)
		require.True(t, result.Env[0] == entry, "at-limit value was truncated")
	})
	t.Run("oversized stream held open without newline", func(t *testing.T) {
		helper, req := hostHelperFixture(t, "unterminated-stdout")
		helper.PrepareTimeout = 20 * time.Second
		got, _ := prepareObservedHostHelper(t, helper, req, "helper ready\n")
		assertExternalHelperFailure(t, got.result, got.err, helperTestSecret)
		require.Regexp(t, `(?i)limit|too (long|large)|exceed|oversiz|64\s*ki?b|65536`, got.err.Error(),
			"must reject for size while stdout is still open")
	})
}

func testExternalHelperRejectedResponseRollback(t *testing.T) {
	helper, req := hostHelperFixture(t, "rollback")
	helper.PrepareTimeout = 20 * time.Second
	got, observer := prepareObservedHostHelper(t, helper, req, "helper ready\n")
	assertExternalHelperFailure(t, got.result, got.err, helperTestSecret)
	// The worker discards cleanup on error. Do not call it, even as a fallback.
	observer.requireClosed(t)
	require.Nil(t, got.cleanup)
}

func testExternalHelperStderrCapture(t *testing.T) {
	helper, req := hostHelperFixture(t, "stderr")
	_ = expectExternalHelperFailure(t, helper, req)
	// The implementation must expose the same capture factory Prepare uses.
	// Inspect the raw retained bytes, before error formatting or redaction.
	factory, ok := any(helper).(interface {
		newStderrCapture() (io.Writer, func() []byte)
	})
	require.True(t, ok, "provide the adapter's actual stderr capture factory")
	sink, retained := factory.newStderrCapture()
	for i := range 16 {
		_, _ = sink.Write(bytes.Repeat([]byte{byte('a' + i)}, 16*1024))
		require.LessOrEqual(t, len(retained()), helperTestLimit, "raw retention after write %d", i+1)
	}
}

func testExternalHelperRedaction(t *testing.T) {
	for _, mode := range []string{"stderr", "stderr-crossing-cap", "protocol-error", "malformed"} {
		t.Run(mode, func(t *testing.T) {
			helper, req := hostHelperFixture(t, mode)
			err := expectExternalHelperFailure(t, helper, req)
			if mode == "stderr" {
				require.False(t, strings.Contains(err.Error(), "fixture-beyond-cap"), "stderr beyond the cap was surfaced")
				require.LessOrEqual(t, strings.Count(err.Error(), "x"), helperTestLimit)
			}
			if mode == "stderr-crossing-cap" {
				require.False(t, strings.Contains(err.Error(), helperCapPrefix), "stderr leaked the clipped secret prefix")
			}
		})
	}
}

func expectExternalHelperFailure(t *testing.T, helper *ExternalHostHelper, req executor.HostHelperRequest) error {
	t.Helper()
	secret := hostHelperFixtureSecret(req.Parameters["mode"])
	result, cleanup, err := helper.Prepare(t.Context(), req, secret)
	if cleanup != nil {
		cleanup = sync.OnceFunc(cleanup)
		t.Cleanup(cleanup)
	}
	assertExternalHelperFailure(t, result, err, secret)
	return err
}

func assertExternalHelperFailure(t *testing.T, result executor.HostHelperResult, err error, secret string) {
	t.Helper()
	require.Error(t, err)
	require.Empty(t, result.Env)
	require.False(t, strings.Contains(err.Error(), secret), "returned error contains the stdin secret")
	encoded, marshalErr := json.Marshal(secret)
	require.NoError(t, marshalErr)
	require.False(t, strings.Contains(err.Error(), string(encoded[1:len(encoded)-1])), "returned error contains the JSON-escaped secret")
}

func TestExternalHostHelperTimeoutKillsGrandchild(t *testing.T) {
	for _, mode := range []string{"stall-on-prepare", "stall-on-cleanup"} {
		t.Run(mode, func(t *testing.T) {
			helper, req := hostHelperFixture(t, mode)
			helper.PrepareTimeout = 3 * time.Second
			helper.CleanupTimeout = 250 * time.Millisecond
			got, observer := prepareObservedHostHelper(t, helper, req, "grandchild ready\n")
			if mode == "stall-on-prepare" {
				assertExternalHelperFailure(t, got.result, got.err, helperTestSecret)
				require.Regexp(t, `(?i)deadline|timed? ?out|timeout`, got.err.Error())
			} else {
				require.NoError(t, got.err)
				require.Equal(t, []string{"SOFA_FIXTURE_READY=1"}, got.result.Env)
				require.NotNil(t, got.cleanup)
				observer.deadline = time.Now().Add(helperWatchdog)
				done := make(chan struct{})
				go func() {
					defer close(done)
					got.cleanup()
				}()
				_ = awaitHostHelperOperation(t, done, observer.deadline, "Cleanup")
			}
			observer.requireClosed(t)
		})
	}
}

func TestExternalHostHelperLeaderExitReapsDescendants(t *testing.T) {
	t.Run("no response timeout", func(t *testing.T) {
		helper, req := hostHelperFixture(t, "leader-exit-on-prepare")
		helper.PrepareTimeout = 300 * time.Millisecond
		got, observer := prepareObservedHostHelper(t, helper, req, "grandchild ready\n")
		assertExternalHelperFailure(t, got.result, got.err, helperTestSecret)
		require.Regexp(t, `(?i)deadline|timed? ?out|timeout`, got.err.Error())
		require.Nil(t, got.cleanup, "failed Prepare must not return cleanup")
		observer.requireClosed(t)
	})
	t.Run("valid response cleanup", func(t *testing.T) {
		helper, req := hostHelperFixture(t, "leader-exit-on-cleanup")
		helper.PrepareTimeout = 5 * time.Second
		helper.CleanupTimeout = 300 * time.Millisecond
		got, observer := prepareObservedHostHelper(t, helper, req, "grandchild ready\n")
		require.NoError(t, got.err)
		require.Equal(t, []string{"SOFA_FIXTURE_READY=1"}, got.result.Env)
		require.NotNil(t, got.cleanup)
		observer.deadline = time.Now().Add(helperWatchdog)
		done := make(chan struct{})
		go func() {
			defer close(done)
			got.cleanup()
		}()
		_ = awaitHostHelperOperation(t, done, observer.deadline, "Cleanup")
		observer.requireClosed(t)
	})
}

func TestExternalHostHelperRejectsNullResponse(t *testing.T) {
	helper, req := hostHelperFixture(t, "null-response")
	result, cleanup, err := helper.Prepare(t.Context(), req, helperTestSecret)
	if cleanup != nil {
		cleanup = sync.OnceFunc(cleanup)
		t.Cleanup(cleanup)
	}
	require.Error(t, err)
	require.Empty(t, result.Env)
	require.Nil(t, cleanup, "null response must not produce cleanup")
	require.Contains(t, err.Error(), "malformed JSON response")

	helper, req = hostHelperFixture(t, "empty-object-response")
	result, cleanup, err = helper.Prepare(t.Context(), req, helperTestSecret)
	if cleanup != nil {
		cleanup = sync.OnceFunc(cleanup)
		t.Cleanup(cleanup)
	}
	require.NoError(t, err)
	require.Empty(t, result.Env)
	require.NotNil(t, cleanup)
	cleanup()
}

func TestExternalHostHelperPreStdinChildCleanup(t *testing.T) {
	helper, req := hostHelperFixture(t, "pre-stdin-child")
	helper.PrepareTimeout = 5 * time.Second
	helper.CleanupTimeout = 500 * time.Millisecond
	listener := listenHostHelperFixture(t)
	t.Setenv("SOFA_299A_PRE_STDIN_OBSERVER", listener.Addr().String())
	deadline := time.Now().Add(helperWatchdog)
	require.NoError(t, listener.SetDeadline(deadline))
	result, cleanup, err := helper.Prepare(t.Context(), req, helperTestSecret)
	if cleanup != nil {
		cleanup = sync.OnceFunc(cleanup)
		t.Cleanup(cleanup)
	}
	require.NoError(t, err)
	require.Equal(t, []string{"SOFA_FIXTURE_PRE_STDIN=1"}, result.Env)
	require.NotNil(t, cleanup)
	conn, err := listener.Accept()
	require.NoError(t, err, "pre-stdin child did not connect")
	observer := observeHostHelperFixture(t, conn, deadline, "grandchild ready\n")
	cleanup()
	observer.requireClosed(t)
}

func TestExternalHostHelperContainmentSetupFailure(t *testing.T) {
	stages := []helperLaunchStage{helperLaunchStageContainment}
	if runtime.GOOS == "windows" {
		stages = append(stages, helperLaunchStageAttach, helperLaunchStageResume)
	}
	for _, stage := range stages {
		t.Run(string(stage), func(t *testing.T) {
			helper, req := hostHelperFixture(t, "")
			marker := filepath.Join(t.TempDir(), "launch-marker")
			t.Setenv("SOFA_299A_LAUNCH_MARKER", marker)
			previous := helperLaunchFailureHook
			helperLaunchFailureHook = func(got helperLaunchStage) error {
				if got == stage {
					return errors.New("fixture containment failure")
				}
				return nil
			}
			t.Cleanup(func() { helperLaunchFailureHook = previous })
			result, cleanup, err := helper.Prepare(t.Context(), req, helperTestSecret)
			if cleanup != nil {
				cleanup = sync.OnceFunc(cleanup)
				t.Cleanup(cleanup)
			}
			require.Error(t, err)
			require.Empty(t, result.Env)
			require.Nil(t, cleanup)
			_, statErr := os.Stat(marker)
			require.ErrorIs(t, statErr, os.ErrNotExist, "helper must not execute after containment setup failure")
		})
	}
}

func TestExternalHostHelperWindowsExecutableLookup(t *testing.T) {
	if runtime.GOOS != "windows" {
		return
	}
	self, err := os.Executable()
	require.NoError(t, err)
	dir := t.TempDir()
	require.True(t, filepath.IsAbs(dir), "fixture directory must be absolute")
	target := filepath.Join(dir, helperTestName+".exe")
	copyHostHelperExecutable(t, self, target)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("PATHEXT", ".EXE")

	cases := []struct {
		name   string
		binary string
	}{
		{name: "basename on PATH", binary: filepath.Base(target)},
		{name: "absolute path without extension", binary: strings.TrimSuffix(target, ".exe")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resolved, err := exec.LookPath(tc.binary)
			require.NoError(t, err)
			require.True(t, strings.EqualFold(resolved, target), "lookup resolved %q instead of %q", resolved, target)
			helper, req := hostHelperFixture(t, "")
			helper.Binary = tc.binary
			result, cleanup, err := helper.Prepare(t.Context(), req, helperTestSecret)
			if cleanup != nil {
				cleanup = sync.OnceFunc(cleanup)
				t.Cleanup(cleanup)
			}
			require.NoError(t, err)
			require.NotNil(t, cleanup)
			require.Equal(t, []string{"SOFA_FIXTURE_READY=left=right"}, result.Env)
			cleanup()
		})
	}
}

func copyHostHelperExecutable(t *testing.T, source, target string) {
	t.Helper()
	in, err := os.Open(source)
	require.NoError(t, err)
	defer func() { _ = in.Close() }()
	out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o700)
	require.NoError(t, err)
	_, err = io.Copy(out, in)
	require.NoError(t, err)
	require.NoError(t, out.Close())
}

type observedHostHelperPrepare struct {
	result  executor.HostHelperResult
	cleanup func()
	err     error
}

type hostHelperObserver struct {
	conn     net.Conn
	reader   *bufio.Reader
	deadline time.Time
}

func listenHostHelperFixture(t *testing.T) *net.TCPListener {
	t.Helper()
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })
	tcp, ok := listener.(*net.TCPListener)
	require.True(t, ok)
	return tcp
}

func prepareObservedHostHelper(t *testing.T, helper *ExternalHostHelper, req executor.HostHelperRequest, ready string) (observedHostHelperPrepare, hostHelperObserver) {
	t.Helper()
	listener := listenHostHelperFixture(t)
	req.Parameters["observer"] = listener.Addr().String()
	// The caller and test fallback cannot release the process before the watchdog.
	ctx, cancel := context.WithTimeout(t.Context(), 35*time.Second)
	t.Cleanup(cancel)
	deadline := time.Now().Add(helperWatchdog)
	require.NoError(t, listener.SetDeadline(deadline))
	done := make(chan observedHostHelperPrepare, 1)
	go func() {
		result, cleanup, err := helper.Prepare(ctx, req, helperTestSecret)
		done <- observedHostHelperPrepare{result, cleanup, err}
	}()
	conn, err := listener.Accept()
	require.NoError(t, err, "fixture did not connect before the watchdog")
	observer := observeHostHelperFixture(t, conn, deadline, ready)
	got := awaitHostHelperOperation(t, done, deadline, "Prepare")
	require.NoError(t, ctx.Err(), "caller context ended before Prepare returned")
	return got, observer
}

func observeHostHelperFixture(t *testing.T, conn net.Conn, deadline time.Time, ready string) hostHelperObserver {
	t.Helper()
	t.Cleanup(func() { _ = conn.Close() })
	require.NoError(t, conn.SetReadDeadline(deadline))
	reader := bufio.NewReader(conn)
	line, err := reader.ReadString('\n')
	require.NoError(t, err, "fixture did not complete its handshake")
	require.Equal(t, ready, line)
	return hostHelperObserver{conn: conn, reader: reader, deadline: deadline}
}

func (o hostHelperObserver) requireClosed(t *testing.T) {
	t.Helper()
	require.NoError(t, o.conn.SetReadDeadline(o.deadline))
	_, err := o.reader.ReadByte()
	require.ErrorIs(t, err, io.EOF, "fixture still owned its socket after teardown")
}

func awaitHostHelperOperation[T any](t *testing.T, done <-chan T, deadline time.Time, operation string) T {
	t.Helper()
	watchdog, cancel := context.WithDeadline(t.Context(), deadline)
	defer cancel()
	select {
	case result := <-done:
		require.NoError(t, watchdog.Err(), "%s exceeded the watchdog", operation)
		return result
	case <-watchdog.Done():
		t.Fatalf("%s did not finish before the watchdog", operation)
		var zero T
		return zero
	}
}

func TestExternalHostHelperWireFixture(t *testing.T) {
	helper, req := hostHelperFixture(t, "")
	marker := filepath.Join(t.TempDir(), "stdin-eof")
	req.Parameters["eof-marker"] = marker
	wire, err := json.Marshal(hostHelperFixtureRequest{
		Helper: req.Helper, SecretName: req.SecretName, SecretScope: req.SecretScope,
		Secret: helperTestSecret, Parameters: req.Parameters,
	})
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, helper.Binary, "host-helper", req.Helper)
	cmd.Stdin = strings.NewReader(string(wire) + "\n")
	stdout, err := cmd.Output()
	require.NoError(t, err)
	require.JSONEq(t, `{"env":["SOFA_FIXTURE_READY=left=right"],"error":""}`, string(stdout))
	got, err := os.ReadFile(marker)
	require.NoError(t, err)
	require.Equal(t, "stdin EOF", string(got))
}

func TestExternalHostHelperObservedFixture(t *testing.T) {
	for _, mode := range []string{"rollback", "unterminated-stdout", "stall-on-cleanup"} {
		t.Run(mode, func(t *testing.T) { checkObservedHostHelperFixture(t, mode) })
	}
}

func checkObservedHostHelperFixture(t *testing.T, mode string) {
	t.Helper()
	helper, req := hostHelperFixture(t, mode)
	listener := listenHostHelperFixture(t)
	req.Parameters["observer"] = listener.Addr().String()
	deadline := time.Now().Add(helperWatchdog)
	require.NoError(t, listener.SetDeadline(deadline))
	ctx, cancel := context.WithDeadline(t.Context(), deadline)
	defer cancel()
	cmd := exec.CommandContext(ctx, helper.Binary, "host-helper", req.Helper)
	stdin, err := cmd.StdinPipe()
	require.NoError(t, err)
	stdout, err := cmd.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, cmd.Start())
	defer func() { _ = cmd.Wait() }()
	require.NoError(t, json.NewEncoder(stdin).Encode(hostHelperFixtureRequest{
		Helper: req.Helper, SecretName: req.SecretName, SecretScope: req.SecretScope,
		Secret: helperTestSecret, Parameters: req.Parameters,
	}))
	conn, err := listener.Accept()
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	if mode == "stall-on-cleanup" {
		_ = observeHostHelperFixture(t, conn, deadline, "grandchild ready\n")
		return // Closing conn releases the grandchild and lets both ancestors exit.
	}
	observer := observeHostHelperFixture(t, conn, deadline, "helper ready\n")
	if mode == "rollback" {
		line, err := bufio.NewReader(stdout).ReadBytes('\n')
		require.NoError(t, err)
		require.JSONEq(t, `{"env":["SOFA_FIXTURE_SAFE=1","FIXTURE_NO_EQUALS"],"error":""}`, string(line))
		require.NoError(t, stdin.Close())
		observer.requireClosed(t)
		return
	}
	frame := make([]byte, helperTestLimit+1)
	_, err = io.ReadFull(stdout, frame)
	require.NoError(t, err)
	require.Equal(t, -1, bytes.IndexByte(frame, '\n'))
}

type slice299aResolverFunc func(context.Context, executor.AssignedTask, string) (HostHelperRegistration, bool, error)

func (f slice299aResolverFunc) Resolve(ctx context.Context, task executor.AssignedTask, name string) (HostHelperRegistration, bool, error) {
	return f(ctx, task, name)
}

func TestHostHelperResolverUsesCurrentAssignment(t *testing.T) {
	lookupErr := errors.New("fixture resolver lookup failed")
	for _, tc := range []struct {
		name  string
		found bool
		err   error
	}{
		{name: "matching registration", found: true},
		{name: "lookup miss does not fall back"},
		{name: "lookup error does not fall back", err: lookupErr},
	} {
		t.Run(tc.name, func(t *testing.T) { checkHostHelperResolverAssignment(t, tc.found, tc.err) })
	}
}

func checkHostHelperResolverAssignment(t *testing.T, found bool, lookupErr error) {
	t.Helper()
	const selected = "resolver-helper"
	start := hostHelperStartRequest()
	task := executor.AssignedTask{TaskID: "task-299a", LeaseID: "lease-299a", Generation: 7, Attempt: 3, Spec: start.Spec}
	secretResolver := hostHelperResolver(helperTestSecret)
	resolved, err := secretResolver.Resolve(t.Context(), task.Spec.Owner, task.Spec.SecretRefs)
	require.NoError(t, err)
	legacy, dynamic := &recordingHostHelper{}, &recordingHostHelper{}
	scope := task.Spec.SecretRefs[0].Scope
	calls := 0
	resolver := slice299aResolverFunc(func(_ context.Context, assigned executor.AssignedTask, name string) (HostHelperRegistration, bool, error) {
		calls++
		require.Equal(t, task, assigned)
		require.Equal(t, selected, name)
		if !found || lookupErr != nil {
			return HostHelperRegistration{}, false, lookupErr
		}
		return HostHelperRegistration{Scopes: []string{scope}, Helper: dynamic}, true, nil
	})
	workers, err := NewTaskWorker(Options{
		Registry: &fakeRegistry{}, Tasks: &fakeTasks{},
		SecretResolver:     secretResolver,
		HostHelpers:        map[string]HostHelperRegistration{selected: {Scopes: []string{scope}, Helper: legacy}},
		HostHelperResolver: resolver,
	})
	require.NoError(t, err)
	t.Cleanup(workers.Stop)
	rt := newTaskRuntime(workers, &activeTask{assign: task, secrets: resolved})
	t.Cleanup(rt.closeHostHelper)
	result, err := rt.PrepareHostHelper(t.Context(), executor.HostHelperRequest{
		Helper: selected, SecretName: task.Spec.SecretRefs[0].Name, SecretScope: scope,
	})
	require.Equal(t, 1, calls)
	require.Zero(t, legacy.callCount())
	if found {
		require.NoError(t, err)
		require.Equal(t, []string{"HELPER_READY=1"}, result.Env)
		require.Equal(t, 1, dynamic.callCount())
		return
	}
	require.Error(t, err)
	if lookupErr != nil {
		require.ErrorIs(t, err, lookupErr)
	}
	require.Empty(t, result.Env)
	require.Zero(t, dynamic.callCount())
}

func TestStaticHostHelperResolver(t *testing.T) {
	expected := HostHelperRegistration{Scopes: []string{"fixture-scope"}, Helper: &recordingHostHelper{}}
	resolver := StaticHostHelperResolver{helperTestName: expected}
	got, found, err := resolver.Resolve(t.Context(), executor.AssignedTask{TaskID: "fixture-task"}, helperTestName)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, expected, got)
	_, found, err = resolver.Resolve(t.Context(), executor.AssignedTask{}, "missing")
	require.NoError(t, err)
	require.False(t, found)
}
