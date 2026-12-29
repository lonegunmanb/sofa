//go:build !windows

package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"

	"github.com/lonegunmanb/sofa/nib/worker"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
)

const (
	slice299aGitToken = "synthetic-299a-cache-token"
	slice299aGitHost  = "slice299a.invalid"
)

var slice299aExecutorBinary string

func TestMain(m *testing.M) {
	tempDir, err := os.MkdirTemp("", "sofa-executor-test-")
	if err != nil {
		fmt.Fprintf(os.Stderr, "sofa-executor tests: create temp dir: %v\n", err)
		os.Exit(1)
	}
	binary := filepath.Join(tempDir, "sofa-executor")
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	cmd := exec.CommandContext(ctx, "go", "build", "-o", binary, ".")
	output, err := cmd.CombinedOutput()
	cancel()
	if err != nil {
		_ = os.RemoveAll(tempDir)
		fmt.Fprintf(os.Stderr, "sofa-executor tests: build binary: %v\n%s", err, output)
		os.Exit(1)
	}
	slice299aExecutorBinary = binary
	code := m.Run()
	_ = os.RemoveAll(tempDir)
	os.Exit(code)
}

func TestSofaExecutorHostHelperGitCredential(t *testing.T) {
	tempRoot, err := os.MkdirTemp("", "sh-") // Keep the Git Unix socket path short.
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(tempRoot) })
	t.Setenv("TMPDIR", tempRoot)
	t.Setenv("NIB_EXECUTOR_ENDPOINT", "")

	binary := buildSlice299aExecutor(t)
	t.Run("token", func(t *testing.T) { testSlice299aToken(t, binary) })
	t.Run("inline SSH", func(t *testing.T) { testSlice299aInlineSSH(t, binary) })
	t.Run("SSH key file", func(t *testing.T) { testSlice299aSSHKeyFile(t, binary) })
	t.Run("premature exit stderr", func(t *testing.T) { testSlice299aPrematureExitStderr(t, binary) })
}

func TestSofaExecutorHostHelperStartupShutdown(t *testing.T) {
	binary := buildSlice299aExecutor(t)
	t.Run("empty stdin", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, binary, "host-helper", "git-credential")
		cmd.Stdin = strings.NewReader("")
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		require.NoError(t, cmd.Run(), "stderr: %s", stderr.String())
		require.Empty(t, stdout.Bytes(), "EOF before request must not emit a response")
	})
	t.Run("nonempty invalid frame", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, binary, "host-helper", "git-credential")
		cmd.Stdin = strings.NewReader("not-json\n")
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		require.Error(t, cmd.Run(), "nonempty invalid frame must fail")
		require.Empty(t, stdout.Bytes(), "invalid frame must not emit a response")
	})
	t.Run("SIGTERM with open stdin pipe", func(t *testing.T) {
		tempRoot, err := os.MkdirTemp("", "sh-cancel-")
		require.NoError(t, err)
		t.Cleanup(func() { _ = os.RemoveAll(tempRoot) })
		t.Setenv("TMPDIR", tempRoot)
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, binary, "host-helper", "git-credential")
		stdin, err := cmd.StdinPipe()
		require.NoError(t, err)
		defer func() { _ = stdin.Close() }()
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		require.NoError(t, cmd.Start())
		time.Sleep(150 * time.Millisecond)
		require.NoError(t, cmd.Process.Signal(syscall.SIGTERM))
		require.NoError(t, cmd.Wait(), "stderr: %s", stderr.String())
		require.Empty(t, stdout.Bytes(), "cancelled startup must not emit a response")
		entries, err := os.ReadDir(tempRoot)
		require.NoError(t, err)
		require.Empty(t, entries, "cancelled startup must not prepare resources")
	})
	t.Run("blocked read cancellation", func(t *testing.T) {
		tempRoot, err := os.MkdirTemp("", "sh-blocked-")
		require.NoError(t, err)
		t.Cleanup(func() { _ = os.RemoveAll(tempRoot) })
		t.Setenv("TMPDIR", tempRoot)
		reader := newBlockingReadCloser()
		ctx, cancel := context.WithCancel(t.Context())
		var stdout bytes.Buffer
		done := make(chan error, 1)
		go func() {
			done <- runHostHelperCommandWithIO(ctx, []string{"git-credential"}, reader, &stdout)
		}()
		select {
		case <-reader.started:
		case <-time.After(5 * time.Second):
			t.Fatal("host-helper did not begin reading the first frame")
		}
		cancel()
		select {
		case err := <-done:
			require.NoError(t, err)
		case <-time.After(5 * time.Second):
			t.Fatal("host-helper did not stop after cancellation")
		}
		require.Empty(t, stdout.Bytes(), "cancelled startup must not emit a response")
		entries, err := os.ReadDir(tempRoot)
		require.NoError(t, err)
		require.Empty(t, entries, "cancelled startup must not prepare resources")
	})
}

type blockingReadCloser struct {
	started   chan struct{}
	closed    chan struct{}
	startOnce sync.Once
	closeOnce sync.Once
}

func newBlockingReadCloser() *blockingReadCloser {
	return &blockingReadCloser{started: make(chan struct{}), closed: make(chan struct{})}
}

func (r *blockingReadCloser) Read([]byte) (int, error) {
	r.startOnce.Do(func() { close(r.started) })
	<-r.closed
	return 0, io.EOF
}

func (r *blockingReadCloser) Close() error {
	r.closeOnce.Do(func() { close(r.closed) })
	return nil
}

func testSlice299aToken(t *testing.T, binary string) {
	t.Helper()
	git, err := exec.LookPath("git")
	require.NoError(t, err, "git is required for the credential-cache fixture")
	req := executor.HostHelperRequest{
		Helper: "git-credential", SecretName: "fixture_token", SecretScope: "git_cred_helper",
		Parameters: map[string]string{"kind": "token", "remote_url": "https://" + slice299aGitHost + "/repo.git"},
	}
	t.Run("via ExternalHostHelper", func(t *testing.T) {
		helper := &worker.ExternalHostHelper{Binary: binary}
		result, cleanup, err := helper.Prepare(t.Context(), req, slice299aGitToken)
		if cleanup != nil {
			cleanup = sync.OnceFunc(cleanup)
			t.Cleanup(cleanup)
		}
		require.NoError(t, err)
		require.NotNil(t, cleanup)
		socket := assertSlice299aCredentialCache(t, git, result.Env)
		cleanup()
		assertSlice299aSocketRemoved(t, socket)
	})
	check := func(t *testing.T, env []string) string { return assertSlice299aCredentialCache(t, git, env) }
	for _, stop := range []string{"stdin EOF", "SIGTERM"} {
		t.Run(stop, func(t *testing.T) { testSlice299aHostHelperCommand(t, binary, req, slice299aGitToken, stop, check) })
	}
}

func testSlice299aInlineSSH(t *testing.T, binary string) {
	t.Helper()
	public, private, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	key, err := ssh.NewPublicKey(public)
	require.NoError(t, err)
	block, err := ssh.MarshalPrivateKey(private, "slice 299a disposable fixture")
	require.NoError(t, err)
	secret := string(pem.EncodeToMemory(block))
	req := executor.HostHelperRequest{
		Helper: "git-credential", SecretName: "fixture_ssh_key", SecretScope: "git_cred_helper",
		Parameters: map[string]string{"kind": "ssh"},
	}
	check := func(t *testing.T, env []string) string { return assertSlice299aSSHAgent(t, env, key) }
	for _, stop := range []string{"stdin EOF", "SIGTERM"} {
		t.Run(stop, func(t *testing.T) { testSlice299aHostHelperCommand(t, binary, req, secret, stop, check) })
	}
}

func testSlice299aSSHKeyFile(t *testing.T, binary string) {
	t.Helper()
	public, private, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	key, err := ssh.NewPublicKey(public)
	require.NoError(t, err)
	block, err := ssh.MarshalPrivateKey(private, "slice 299a disposable key file")
	require.NoError(t, err)
	keyBytes := pem.EncodeToMemory(block)
	keyPath := filepath.Join(t.TempDir(), "disposable-ssh-key")
	require.NoError(t, os.WriteFile(keyPath, keyBytes, 0o600))
	keyLines := strings.Split(strings.TrimSpace(string(keyBytes)), "\n")
	require.GreaterOrEqual(t, len(keyLines), 3)
	keyPayload := keyLines[1]
	req := executor.HostHelperRequest{
		Helper: "git-credential", SecretName: "fixture_ssh_key_file", SecretScope: "git_cred_helper",
		Parameters: map[string]string{"kind": "ssh"},
	}
	check := func(t *testing.T, env []string) string {
		socket := assertSlice299aSSHAgent(t, env, key)
		joined := strings.Join(env, "\n")
		require.NotContains(t, joined, keyPath, "SSH key path leaked into returned env")
		require.NotContains(t, joined, string(keyBytes), "SSH key contents leaked into returned env")
		require.NotContains(t, joined, keyPayload, "SSH key payload leaked into returned env")
		return socket
	}
	t.Run("via ExternalHostHelper", func(t *testing.T) {
		helper := &worker.ExternalHostHelper{Binary: binary}
		result, cleanup, err := helper.Prepare(t.Context(), req, keyPath)
		if cleanup != nil {
			cleanup = sync.OnceFunc(cleanup)
			t.Cleanup(cleanup)
		}
		require.NoError(t, err)
		require.NotNil(t, cleanup)
		socket := check(t, result.Env)
		cleanup()
		assertSlice299aSocketRemoved(t, socket)
	})
	t.Run("missing key file", func(t *testing.T) {
		missing := filepath.Join(t.TempDir(), "missing-ssh-key")
		helper := &worker.ExternalHostHelper{Binary: binary}
		result, cleanup, err := helper.Prepare(t.Context(), req, missing)
		if cleanup != nil {
			cleanup = sync.OnceFunc(cleanup)
			t.Cleanup(cleanup)
		}
		require.Error(t, err)
		require.Empty(t, result.Env)
		require.Nil(t, cleanup)
		require.NotContains(t, err.Error(), missing, "missing key path leaked into error")
	})
	for _, stop := range []string{"stdin EOF", "SIGTERM"} {
		t.Run(stop, func(t *testing.T) {
			testSlice299aHostHelperCommand(t, binary, req, keyPath, stop, check, keyPayload)
		})
	}
}

func testSlice299aPrematureExitStderr(t *testing.T, binary string) {
	t.Helper()
	const syntheticSecret = "synthetic-299a-premature-exit-secret"
	script := filepath.Join(t.TempDir(), "early-exit-helper")
	scriptBody := "#!/bin/sh\nIFS= read -r line || true\nprintf 'fixture diagnostic: %s\\n' \"$line\" >&2\nexit 1\n"
	require.NoError(t, os.WriteFile(script, []byte(scriptBody), 0o700))
	helper := &worker.ExternalHostHelper{Binary: script}
	result, cleanup, err := helper.Prepare(t.Context(), executor.HostHelperRequest{Helper: "fixture-helper"}, syntheticSecret)
	if cleanup != nil {
		cleanup = sync.OnceFunc(cleanup)
		t.Cleanup(cleanup)
	}
	require.Error(t, err)
	require.Empty(t, result.Env)
	require.Nil(t, cleanup)
	require.Contains(t, err.Error(), "fixture diagnostic:")
	assertSlice299aNoSecret(t, err.Error(), syntheticSecret)

	t.Run("compiled CLI invalid frame", func(t *testing.T) {
		testSlice299aCLIPrematureExitStderr(t, binary, syntheticSecret)
	})
}

func testSlice299aCLIPrematureExitStderr(t *testing.T, binary, syntheticSecret string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary, "host-helper", "git-credential")
	cmd.Stdin = strings.NewReader(`{"helper":"git-credential","secret":"` + syntheticSecret + `"`)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	require.Error(t, err, "invalid frame must exit non-zero")
	require.Empty(t, stdout.Bytes(), "helper must not emit a response on an invalid frame")
	assertSlice299aNoSecret(t, stderr.String(), syntheticSecret)
}

func buildSlice299aExecutor(t *testing.T) string {
	t.Helper()
	require.NotEmpty(t, slice299aExecutorBinary, "sofa-executor test binary was not built")
	return slice299aExecutorBinary
}

func testSlice299aHostHelperCommand(
	t *testing.T,
	binary string,
	req executor.HostHelperRequest,
	secret, stop string,
	check func(*testing.T, []string) string,
	forbidden ...string,
) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary, "host-helper", "git-credential")
	stdin, err := cmd.StdinPipe()
	require.NoError(t, err)
	stdout, err := cmd.StdoutPipe()
	require.NoError(t, err)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	require.NoError(t, cmd.Start())
	waited := false
	defer func() {
		if !waited {
			_ = cmd.Process.Kill()
			_ = stdout.Close()
			_ = cmd.Wait()
		}
	}()
	stopReading := context.AfterFunc(ctx, func() { _ = stdout.Close() })
	defer stopReading()
	writeErr := json.NewEncoder(stdin).Encode(map[string]any{
		"helper": req.Helper, "secret_name": req.SecretName, "secret_scope": req.SecretScope,
		"secret": secret, "parameters": req.Parameters,
	})
	reader := bufio.NewReader(stdout)
	line, readErr := reader.ReadBytes('\n')
	require.NoError(t, writeErr)
	if readErr != nil {
		_ = stdin.Close()
		_ = cmd.Wait()
		waited = true
		assertSlice299aNoSecret(t, stderr.String(), secret)
		for _, value := range forbidden {
			if value != "" {
				assertSlice299aNoSecret(t, stderr.String(), value)
			}
		}
		require.NoError(t, readErr, "helper did not emit a line of JSON (stderr: %s)", stderr.String())
	}
	assertSlice299aNoSecret(t, string(line), secret)
	for _, value := range forbidden {
		if value != "" {
			assertSlice299aNoSecret(t, string(line), value)
		}
	}
	var response struct {
		Env   []string `json:"env"`
		Error string   `json:"error"`
	}
	require.NoError(t, json.Unmarshal(line, &response))
	require.Empty(t, response.Error)
	socket := check(t, response.Env)
	if stop == "stdin EOF" {
		require.NoError(t, stdin.Close())
	} else {
		require.NoError(t, cmd.Process.Signal(syscall.SIGTERM))
	}
	tail, err := io.ReadAll(reader)
	require.NoError(t, err)
	require.Zero(t, len(tail), "helper must emit exactly one response line")
	err = cmd.Wait()
	waited = true
	require.NoError(t, err, "helper must exit zero after cleanup")
	assertSlice299aNoSecret(t, stderr.String(), secret)
	for _, value := range forbidden {
		if value != "" {
			assertSlice299aNoSecret(t, stderr.String(), value)
		}
	}
	assertSlice299aSocketRemoved(t, socket)
}

func assertSlice299aNoSecret(t *testing.T, text, secret string) {
	t.Helper()
	quoted, err := json.Marshal(secret)
	require.NoError(t, err)
	require.False(t, strings.Contains(text, secret), "command output contains the request secret")
	require.False(t, strings.Contains(text, string(quoted[1:len(quoted)-1])), "command output contains the JSON-escaped request secret")
}

func assertSlice299aSSHAgent(t *testing.T, env []string, key ssh.PublicKey) string {
	t.Helper()
	var socket string
	for _, entry := range env {
		if value, ok := strings.CutPrefix(entry, "SSH_AUTH_SOCK="); ok {
			socket = value
		}
	}
	require.True(t, filepath.IsAbs(socket), "expected an absolute SSH agent socket path")
	info, err := os.Stat(socket)
	require.NoError(t, err)
	require.NotZero(t, info.Mode()&os.ModeSocket)
	conn, err := net.DialTimeout("unix", socket, 5*time.Second)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	require.NoError(t, conn.SetDeadline(time.Now().Add(5*time.Second)))
	keys, err := agent.NewClient(conn).List()
	require.NoError(t, err)
	require.Len(t, keys, 1)
	require.Equal(t, key.Marshal(), keys[0].Blob)
	return socket
}

func assertSlice299aCredentialCache(t *testing.T, git string, env []string) string {
	t.Helper()
	require.False(t, strings.Contains(strings.Join(env, "\n"), slice299aGitToken), "credential token leaked into returned env")
	var socket string
	for _, entry := range env {
		if value, ok := strings.CutPrefix(entry, "GIT_CONFIG_VALUE_1=cache --socket="); ok {
			socket = value
		}
	}
	require.True(t, filepath.IsAbs(socket), "expected an absolute socket path")
	info, err := os.Stat(socket)
	require.NoError(t, err)
	require.NotZero(t, info.Mode()&os.ModeSocket)
	t.Cleanup(func() {
		// Emergency fallback if a failing implementation left the cache running.
		if _, err := os.Stat(socket); err == nil {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, git, "credential-cache", "--socket", socket, "exit")
			_ = cmd.Run()
		}
	})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, git, "credential", "fill")
	cmd.Dir = t.TempDir()
	cmd.Env = append(slice299aGitEnv(), env...)
	cmd.Stdin = strings.NewReader(fmt.Sprintf("protocol=https\nhost=%s\n\n", slice299aGitHost))
	credential, err := cmd.Output()
	require.NoError(t, err)
	require.True(t, bytes.Contains(credential, []byte("password="+slice299aGitToken+"\n")), "Git did not retrieve the prepared credential")
	return socket
}

func slice299aGitEnv() []string {
	var env []string
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		if !strings.HasPrefix(strings.ToUpper(key), "GIT_") {
			env = append(env, entry)
		}
	}
	return append(env, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_TERMINAL_PROMPT=0")
}

func assertSlice299aSocketRemoved(t *testing.T, socket string) {
	t.Helper()
	_, err := os.Lstat(socket)
	require.ErrorIs(t, err, os.ErrNotExist, "credential socket still exists after helper cleanup")
}
