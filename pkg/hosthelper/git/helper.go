// Package githost implements the Git-specific host helper used by sofa
// executors. It lives outside nib so the substrate stays Git-agnostic.
package githost

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"

	"github.com/lonegunmanb/sofa/nib/worker/executor"
)

const (
	// HelperName is the opaque helper identifier used in host-helper requests.
	HelperName = "git-credential"
	// ParameterKind selects token or ssh credential handling.
	ParameterKind = "kind"
	// ParameterRemoteURL carries the repository URL for token helper binding.
	ParameterRemoteURL = "remote_url"
	// KindToken selects HTTPS credential-cache setup.
	KindToken = "token"
	// KindSSH selects SSH authentication setup.
	KindSSH = "ssh"
)

// Helper prepares non-secret Git authentication environment entries while
// keeping resolved secret values in trusted host memory.
type Helper struct{}

// New returns a stateless Git host helper.
func New() *Helper { return &Helper{} }

// Prepare implements worker.HostHelper.
func (*Helper) Prepare(
	ctx context.Context,
	req executor.HostHelperRequest,
	secret string,
) (executor.HostHelperResult, func(), error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return executor.HostHelperResult{}, nil, err
	}
	if strings.TrimSpace(secret) == "" {
		return executor.HostHelperResult{}, nil, errors.New("git host helper: secret value is empty")
	}
	switch strings.TrimSpace(req.Parameters[ParameterKind]) {
	case KindToken:
		return prepareTokenHelper(ctx, req.Parameters[ParameterRemoteURL], secret)
	case KindSSH:
		return prepareSSHHelper(ctx, secret)
	default:
		return executor.HostHelperResult{}, nil, errors.New("git host helper: unsupported credential kind")
	}
}

func prepareTokenHelper(
	ctx context.Context,
	remoteURL, token string,
) (executor.HostHelperResult, func(), error) {
	parsed, err := parseHTTPRemoteURL(remoteURL)
	if err != nil {
		return executor.HostHelperResult{}, nil, err
	}
	gitBin, err := exec.LookPath("git")
	if err != nil {
		return executor.HostHelperResult{}, nil, fmt.Errorf("git host helper: git binary is required: %w", err)
	}
	dir, err := os.MkdirTemp("", "sofa-git-auth-*")
	if err != nil {
		return executor.HostHelperResult{}, nil, fmt.Errorf("git host helper: create cache directory: %w", err)
	}
	socket := filepath.Join(dir, "cred.sock")
	if err := approveCredential(ctx, gitBin, dir, socket, parsed, token); err != nil {
		_ = os.RemoveAll(dir)
		return executor.HostHelperResult{}, nil, err
	}
	cleanup := func() {
		stopCredentialCache(gitBin, dir, socket)
		_ = os.RemoveAll(dir)
	}
	result := executor.HostHelperResult{Env: []string{
		"GIT_TERMINAL_PROMPT=0",
		"GIT_CONFIG_COUNT=2",
		"GIT_CONFIG_KEY_0=credential.helper",
		"GIT_CONFIG_VALUE_0=",
		"GIT_CONFIG_KEY_1=credential.helper",
		"GIT_CONFIG_VALUE_1=cache --socket=" + socket,
	}}
	return result, cleanup, nil
}

func parseHTTPRemoteURL(raw string) (*url.URL, error) {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || parsed.Host == "" || (parsed.Scheme != "https" && parsed.Scheme != "http") {
		return nil, errors.New("git host helper: token authentication requires an http(s) repository url")
	}
	return parsed, nil
}

func approveCredential(ctx context.Context, gitBin, dir, socket string, parsed *url.URL, token string) error {
	//nolint:gosec // G204: executes the vetted git binary resolved via exec.LookPath with fixed arguments
	cmd := exec.CommandContext(ctx, gitBin,
		"-c", "credential.helper=",
		"-c", "credential.helper=cache --socket="+socket,
		"credential", "approve",
	)
	cmd.Dir = dir
	cmd.Env = isolatedGitEnv(dir)
	cmd.Stdin = strings.NewReader(fmt.Sprintf(
		"protocol=%s\nhost=%s\nusername=x-access-token\npassword=%s\n\n",
		parsed.Scheme, parsed.Host, token,
	))
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("git host helper: prepare credential cache: %w", err)
	}
	return nil
}

func stopCredentialCache(gitBin, dir, socket string) {
	if strings.TrimSpace(socket) == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	//nolint:gosec // G204: executes the vetted git binary resolved via exec.LookPath with fixed arguments
	cmd := exec.CommandContext(ctx, gitBin, "credential-cache", "--socket", socket, "exit")
	cmd.Dir = dir
	cmd.Env = isolatedGitEnv(dir)
	_ = cmd.Run()
}

func isolatedGitEnv(dir string) []string {
	env := make([]string, 0, len(os.Environ())+5)
	for _, entry := range os.Environ() {
		key, _, ok := strings.Cut(entry, "=")
		if !ok || unsafeGitEnvKey(key) {
			continue
		}
		env = append(env, entry)
	}
	return append(env,
		"GIT_TERMINAL_PROMPT=0",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_SYSTEM="+os.DevNull,
		"GIT_CONFIG_GLOBAL="+os.DevNull,
		"GIT_CEILING_DIRECTORIES="+filepath.Dir(dir),
	)
}

func unsafeGitEnvKey(key string) bool {
	switch key {
	case "GIT_DIR", "GIT_WORK_TREE", "GIT_COMMON_DIR", "GIT_NAMESPACE",
		"GIT_INDEX_FILE", "GIT_OBJECT_DIRECTORY", "GIT_ALTERNATE_OBJECT_DIRECTORIES",
		"GIT_CONFIG", "GIT_CONFIG_GLOBAL", "GIT_CONFIG_SYSTEM", "GIT_CONFIG_NOSYSTEM",
		"GIT_CONFIG_COUNT", "GIT_CONFIG_PARAMETERS", "GIT_CEILING_DIRECTORIES",
		"GIT_DISCOVERY_ACROSS_FILESYSTEM", "GIT_TERMINAL_PROMPT":
		return true
	}
	return strings.HasPrefix(key, "GIT_CONFIG_KEY_") || strings.HasPrefix(key, "GIT_CONFIG_VALUE_")
}

func prepareSSHHelper(ctx context.Context, secret string) (executor.HostHelperResult, func(), error) {
	keyValue := strings.TrimSpace(secret)
	if strings.HasPrefix(keyValue, "-----BEGIN") {
		return prepareInlineSSHHelper(ctx, keyValue)
	}
	slashPath := strings.ReplaceAll(filepath.ToSlash(keyValue), `"`, `\"`)
	command := fmt.Sprintf(
		`ssh -i "%s" -o IdentitiesOnly=yes -o BatchMode=yes -o StrictHostKeyChecking=accept-new`,
		slashPath,
	)
	return executor.HostHelperResult{Env: []string{"GIT_SSH_COMMAND=" + command}}, nil, nil
}

func prepareInlineSSHHelper(ctx context.Context, privateKey string) (executor.HostHelperResult, func(), error) {
	socket, cleanup, err := startInMemoryAgent(ctx, privateKey)
	if err != nil {
		return executor.HostHelperResult{}, nil, err
	}
	result := executor.HostHelperResult{Env: []string{
		"SSH_AUTH_SOCK=" + socket,
		"GIT_SSH_COMMAND=ssh -o BatchMode=yes -o StrictHostKeyChecking=accept-new",
	}}
	return result, cleanup, nil
}

func startInMemoryAgent(ctx context.Context, privateKey string) (string, func(), error) {
	keyBytes := []byte(privateKey)
	if !strings.HasSuffix(privateKey, "\n") {
		keyBytes = append(keyBytes, '\n')
	}
	privateKeyValue, err := ssh.ParseRawPrivateKey(keyBytes)
	if err != nil {
		return "", nil, fmt.Errorf("git host helper: parse inline ssh key: %w", err)
	}
	keyring := agent.NewKeyring()
	if err := keyring.Add(agent.AddedKey{PrivateKey: privateKeyValue}); err != nil {
		return "", nil, fmt.Errorf("git host helper: add inline ssh key: %w", err)
	}
	dir, err := os.MkdirTemp("", "sofa-ssh-agent-*")
	if err != nil {
		return "", nil, fmt.Errorf("git host helper: create ssh agent directory: %w", err)
	}
	socket := filepath.Join(dir, "agent.sock")
	var listenConfig net.ListenConfig
	listener, err := listenConfig.Listen(ctx, "unix", socket)
	if err != nil {
		_ = os.RemoveAll(dir)
		return "", nil, fmt.Errorf("git host helper: listen ssh agent: %w", err)
	}
	if err := os.Chmod(socket, 0o600); err != nil {
		_ = listener.Close()
		_ = os.RemoveAll(dir)
		return "", nil, fmt.Errorf("git host helper: restrict ssh agent socket: %w", err)
	}
	done := make(chan struct{})
	go serveInMemoryAgent(listener, keyring, done)
	var once sync.Once
	cleanup := func() {
		once.Do(func() {
			_ = listener.Close()
			<-done
			_ = os.RemoveAll(dir)
		})
	}
	return socket, cleanup, nil
}

func serveInMemoryAgent(listener net.Listener, keyring agent.Agent, done chan<- struct{}) {
	defer close(done)
	for {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		go func() {
			defer func() { _ = conn.Close() }()
			_ = agent.ServeAgent(keyring, conn)
		}()
	}
}
