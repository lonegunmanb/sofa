package githost

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"

	"github.com/lonegunmanb/sofa/nib/worker/executor"
)

func TestHelperTokenKeepsSecretOutOfArgsAndEnv(t *testing.T) {
	const rawToken = "ghp_host_only_secret_0123456789"
	binDir := t.TempDir()
	argsFile := filepath.Join(t.TempDir(), "args.txt")
	tempRoot := t.TempDir()
	fakeGit := filepath.Join(binDir, "git")
	script := "#!/bin/sh\nprintf '%s\\n' \"$@\" > \"$CAPTURE_GIT_ARGS\"\ncat > /dev/null\n"
	require.NoError(t, os.WriteFile(fakeGit, []byte(script), 0o700))
	t.Setenv("CAPTURE_GIT_ARGS", argsFile)
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("TMPDIR", tempRoot) //nolint:tmgocheck // POSIX host-helper test redirects os.TempDir via TMPDIR

	result, cleanup, err := New().Prepare(context.Background(), executor.HostHelperRequest{
		Helper:      HelperName,
		SecretName:  "git_token",
		SecretScope: "git_cred_helper",
		Parameters: map[string]string{
			ParameterKind:      KindToken,
			ParameterRemoteURL: "https://github.com/acme/repo.git",
		},
	}, rawToken)
	require.NoError(t, err)
	require.NotNil(t, cleanup)
	t.Cleanup(cleanup)

	args, err := os.ReadFile(argsFile)
	require.NoError(t, err)
	require.NotContains(t, string(args), rawToken)
	require.Contains(t, string(args), "credential")
	require.Contains(t, string(args), "approve")
	for _, entry := range result.Env {
		require.NotContains(t, entry, rawToken, "raw token must never leave the host helper")
	}
	require.Contains(t, result.Env, "GIT_CONFIG_COUNT=2")
	require.Contains(t, result.Env, "GIT_CONFIG_KEY_1=credential.helper")
	value := envValue(result.Env, "GIT_CONFIG_VALUE_1")
	require.True(t, strings.HasPrefix(value, "cache --socket="), value)
	assertNoRegularFilesUnder(t, tempRoot)
}

func TestHelperTokenApprovalIsolatesInheritedPersistentHelpers(t *testing.T) {
	gitBin, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git binary required")
	}
	const rawToken = "ghp_host_persistent_helper_0123456789"
	hostRoot := t.TempDir()
	homeDir := filepath.Join(hostRoot, "home")
	require.NoError(t, os.MkdirAll(homeDir, 0o700))
	globalConfig := filepath.Join(hostRoot, "global.gitconfig")
	globalStore := filepath.Join(hostRoot, "global-store.txt")
	require.NoError(t, os.WriteFile(globalConfig, []byte(
		"[credential]\n\thelper = store --file="+globalStore+"\n",
	), 0o600))
	paramStore := filepath.Join(hostRoot, "param-store.txt")
	repoDir := filepath.Join(hostRoot, "repo")
	require.NoError(t, os.MkdirAll(repoDir, 0o700))
	repoStore := filepath.Join(hostRoot, "repo-store.txt")
	require.NoError(t, os.WriteFile(filepath.Join(repoDir, "config"), []byte(
		"[credential]\n\thelper = store --file="+repoStore+"\n",
	), 0o600))
	tempRoot := t.TempDir()
	t.Setenv("HOME", homeDir)
	t.Setenv("GIT_CONFIG_GLOBAL", globalConfig)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "0")
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "credential.helper")
	t.Setenv("GIT_CONFIG_VALUE_0", "store --file="+paramStore)
	t.Setenv("GIT_DIR", repoDir)
	t.Setenv("TMPDIR", tempRoot) //nolint:tmgocheck // POSIX host-helper test redirects os.TempDir via TMPDIR

	result, cleanup, err := New().Prepare(context.Background(), executor.HostHelperRequest{
		Helper:      HelperName,
		SecretName:  "git_token",
		SecretScope: "git_cred_helper",
		Parameters: map[string]string{
			ParameterKind:      KindToken,
			ParameterRemoteURL: "https://github.com/acme/repo.git",
		},
	}, rawToken)
	require.NoError(t, err)
	require.NotNil(t, cleanup)
	t.Cleanup(cleanup)

	socket := credentialCacheSocketFromEnv(t, result.Env)
	fill := exec.CommandContext(context.Background(), gitBin,
		"-c", "credential.helper=",
		"-c", "credential.helper=cache --socket="+socket,
		"credential", "fill",
	)
	fill.Env = cleanGitTestEnv(homeDir)
	fill.Stdin = strings.NewReader("protocol=https\nhost=github.com\nusername=x-access-token\n\n")
	out, err := fill.Output()
	require.NoError(t, err, "per-attempt memory cache must hold the approved token")
	assert.Contains(t, string(out), "password="+rawToken)

	for _, storePath := range []string{globalStore, paramStore, repoStore} {
		_, statErr := os.Stat(storePath)
		assert.ErrorIs(t, statErr, os.ErrNotExist, "persistent helper store %s must not be written", storePath)
	}
	assertNoFileContains(t, hostRoot, rawToken)
	assertNoFileContains(t, tempRoot, rawToken)

	cleanup()
	_, statErr := os.Stat(socket)
	assert.ErrorIs(t, statErr, os.ErrNotExist)
}

func TestHelperInlineSSHKeyStaysInMemoryInAgentSocket(t *testing.T) {
	tempRoot := t.TempDir()
	t.Setenv("TMPDIR", tempRoot) //nolint:tmgocheck // POSIX host-helper test redirects os.TempDir via TMPDIR
	privateKey, publicKey := testOpenSSHPrivateKey(t)

	result, cleanup, err := New().Prepare(context.Background(), executor.HostHelperRequest{
		Helper:      HelperName,
		SecretName:  "ssh_key",
		SecretScope: "git_cred_helper",
		Parameters:  map[string]string{ParameterKind: KindSSH},
	}, privateKey)
	require.NoError(t, err)
	require.NotNil(t, cleanup)

	socket := envValue(result.Env, "SSH_AUTH_SOCK")
	require.NotEmpty(t, socket)
	assertAgentHasKey(t, socket, publicKey)
	assertNoRegularFilesUnder(t, tempRoot)
	assert.NotContains(t, envValue(result.Env, "GIT_SSH_COMMAND"), " -i ")

	cleanup()
	_, statErr := os.Stat(socket)
	require.ErrorIs(t, statErr, os.ErrNotExist)
}

func TestHelperSSHPathAndMalformedInlineKey(t *testing.T) {
	path := "/host/keys/id_ed25519"
	result, cleanup, err := New().Prepare(context.Background(), executor.HostHelperRequest{
		Parameters: map[string]string{ParameterKind: KindSSH},
	}, path)
	require.NoError(t, err)
	require.Nil(t, cleanup)
	require.Contains(t, envValue(result.Env, "GIT_SSH_COMMAND"), `-i "`+path+`"`)

	_, _, err = New().Prepare(context.Background(), executor.HostHelperRequest{
		Parameters: map[string]string{ParameterKind: KindSSH},
	}, "-----BEGIN OPENSSH PRIVATE KEY-----\nINVALID\n-----END OPENSSH PRIVATE KEY-----")
	require.Error(t, err)
	require.Contains(t, err.Error(), "parse inline ssh key")
}

func TestHelperRejectsInvalidCredentialInputs(t *testing.T) {
	_, _, err := New().Prepare(context.Background(), executor.HostHelperRequest{
		Parameters: map[string]string{ParameterKind: KindToken, ParameterRemoteURL: "ssh://git@github.com/acme/repo.git"},
	}, "host-only-token")
	require.Error(t, err)
	require.Contains(t, err.Error(), "http(s)")

	_, _, err = New().Prepare(context.Background(), executor.HostHelperRequest{
		Parameters: map[string]string{ParameterKind: "unsupported"},
	}, "host-only-token")
	require.Error(t, err)
	require.Contains(t, err.Error(), "unsupported credential kind")

	_, _, err = New().Prepare(context.Background(), executor.HostHelperRequest{
		Parameters: map[string]string{ParameterKind: KindToken, ParameterRemoteURL: "https://github.com/acme/repo.git"},
	}, "   ")
	require.Error(t, err)
	require.Contains(t, err.Error(), "secret value is empty")
}

func testOpenSSHPrivateKey(t *testing.T) (string, []byte) {
	t.Helper()
	_, privateKey, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	signer, err := ssh.NewSignerFromKey(privateKey)
	require.NoError(t, err)
	block, err := ssh.MarshalPrivateKey(privateKey, "")
	require.NoError(t, err)
	encoded := string(pem.EncodeToMemory(block))
	require.Contains(t, encoded, "-----BEGIN OPENSSH PRIVATE KEY-----")
	return encoded, signer.PublicKey().Marshal()
}

func assertAgentHasKey(t *testing.T, socket string, expected []byte) {
	t.Helper()
	conn, err := net.Dial("unix", socket)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	keys, err := agent.NewClient(conn).List()
	require.NoError(t, err)
	require.Len(t, keys, 1)
	assert.Equal(t, expected, keys[0].Blob)
}

func assertNoRegularFilesUnder(t *testing.T, root string) {
	t.Helper()
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.Type().IsRegular() {
			t.Fatalf("unexpected regular file under temp root: %s", path)
		}
		return nil
	})
	require.NoError(t, err)
}

func assertNoFileContains(t *testing.T, root, needle string) {
	t.Helper()
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if !entry.Type().IsRegular() {
			return nil
		}
		data, readErr := os.ReadFile(path)
		if readErr != nil {
			return readErr
		}
		if strings.Contains(string(data), needle) {
			t.Fatalf("secret value persisted in %s", path)
		}
		return nil
	})
	require.NoError(t, err)
}

func credentialCacheSocketFromEnv(t *testing.T, env []string) string {
	t.Helper()
	const prefix = "cache --socket="
	for _, entry := range env {
		key, value, ok := strings.Cut(entry, "=")
		if ok && strings.HasPrefix(key, "GIT_CONFIG_VALUE_") && strings.HasPrefix(value, prefix) {
			return strings.TrimPrefix(value, prefix)
		}
	}
	t.Fatal("host helper env is missing the per-attempt credential cache socket")
	return ""
}

func cleanGitTestEnv(home string) []string {
	env := make([]string, 0, len(os.Environ())+4)
	for _, entry := range os.Environ() {
		key, _, ok := strings.Cut(entry, "=")
		if !ok || strings.HasPrefix(key, "GIT_") {
			continue
		}
		env = append(env, entry)
	}
	return append(env,
		"HOME="+home,
		"GIT_TERMINAL_PROMPT=0",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL="+os.DevNull,
	)
}

func envValue(env []string, key string) string {
	prefix := key + "="
	for _, entry := range env {
		if strings.HasPrefix(entry, prefix) {
			return strings.TrimPrefix(entry, prefix)
		}
	}
	return ""
}
