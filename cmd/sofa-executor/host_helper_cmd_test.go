package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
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

func TestSofaExecutorHostHelperGitCredential(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the Git credential fixtures need Unix sockets")
	}
	tempRoot, err := os.MkdirTemp("", "sh-") // Keep the Git Unix socket path short.
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(tempRoot) })
	t.Setenv("TMPDIR", tempRoot) //nolint:tmgocheck // Keep helper sockets in the short temporary directory.
	t.Setenv("NIB_EXECUTOR_ENDPOINT", "")

	binary := buildSlice299aExecutor(t)
	t.Run("token", func(t *testing.T) { testSlice299aToken(t, binary) })
	t.Run("inline SSH", func(t *testing.T) { testSlice299aInlineSSH(t, binary) })
}

func testSlice299aToken(t *testing.T, binary string) {
	t.Helper()
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git is required for the credential-cache fixture")
	}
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
		if err != nil && err.Error() == "external host helper is not implemented" {
			// PENDING_IMPL: the adapter reaches the installed executor command through the wire protocol.
			t.Skip("pending implementation in next worker")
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

func buildSlice299aExecutor(t *testing.T) string {
	t.Helper()
	name := "sofa-executor"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	binary := filepath.Join(t.TempDir(), name)
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "go", "build", "-o", binary, ".")
	output, err := cmd.CombinedOutput()
	require.NoError(t, err, "build sofa-executor: %s", output)
	return binary
}

func testSlice299aHostHelperCommand(t *testing.T, binary string, req executor.HostHelperRequest, secret, stop string, check func(*testing.T, []string) string) {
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
	if errors.Is(readErr, io.EOF) && len(line) == 0 {
		waitErr := cmd.Wait()
		waited = true
		assertSlice299aNoSecret(t, stderr.String(), secret)
		if waitErr != nil && strings.Contains(stderr.String(), "--listen or NIB_EXECUTOR_ENDPOINT is required") {
			// PENDING_IMPL: host-helper dispatch precedes normal executor server startup.
			t.Skip("pending implementation in next worker")
		}
	}
	require.NoError(t, writeErr)
	require.NoError(t, readErr, "helper did not emit a line of JSON")
	assertSlice299aNoSecret(t, string(line), secret)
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
