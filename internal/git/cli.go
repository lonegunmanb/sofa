package git

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode"
)

// CLIAdapterOptions configures a CLIAdapter.
type CLIAdapterOptions struct {
	GitBin                    string
	LookupEnv                 func(string) (string, bool)
	PrepareAuth               func(ctx context.Context, repoURL string, auth AuthConfig) ([]string, error)
	Ledger                    *Ledger
	RemoteRetry               RemoteRetryOptions
	RemoteBranchDeleteTimeout time.Duration
}

// CLIAdapter implements Adapter by invoking the host git CLI without persisting credentials.
type CLIAdapter struct {
	GitBin      string
	LookupEnv   func(string) (string, bool)
	PrepareAuth func(ctx context.Context, repoURL string, auth AuthConfig) ([]string, error)
	Ledger      *Ledger
	// remoteRetry bounds retries for remote-network operations (ls-remote, fetch, push).
	remoteRetry RemoteRetryOptions
	// branchDeleteTimeout bounds each ls-remote and push batch used by branch cleanup.
	branchDeleteTimeout time.Duration
	// runGitHook is a package-internal test seam: when set it observes/replaces every git
	// invocation, letting unit tests assert exact command shapes without spawning git.
	runGitHook func(ctx context.Context, workDir string, env, secrets []string, args ...string) (string, string, int, error)
}

// NewCLIAdapter creates a CLIAdapter with default git binary and os.LookupEnv when omitted.
func NewCLIAdapter(opts CLIAdapterOptions) *CLIAdapter {
	gitBin := strings.TrimSpace(opts.GitBin)
	if gitBin == "" {
		gitBin = "git"
	}
	lookup := opts.LookupEnv
	if lookup == nil {
		lookup = os.LookupEnv
	}
	return &CLIAdapter{
		GitBin:              gitBin,
		LookupEnv:           lookup,
		PrepareAuth:         opts.PrepareAuth,
		Ledger:              opts.Ledger,
		remoteRetry:         opts.RemoteRetry,
		branchDeleteTimeout: opts.RemoteBranchDeleteTimeout,
	}
}

var _ Adapter = (*CLIAdapter)(nil)

func (a *CLIAdapter) gitBin() string {
	if a != nil && strings.TrimSpace(a.GitBin) != "" {
		return a.GitBin
	}
	return "git"
}

func (a *CLIAdapter) lookupEnvFunc() func(string) (string, bool) {
	if a != nil && a.LookupEnv != nil {
		return a.LookupEnv
	}
	return os.LookupEnv
}

func (a *CLIAdapter) buildAuthEnvCtx(ctx context.Context, repoURL string, auth AuthConfig) ([]string, []string, func(), error) {
	noop := func() {}
	if auth.TokenRef != nil && auth.SSHKeyRef != nil {
		return nil, nil, noop, errors.New("token_ref and ssh_key_ref are mutually exclusive")
	}
	if a != nil && a.PrepareAuth != nil && (auth.TokenRef != nil || auth.SSHKeyRef != nil) {
		if ctx == nil {
			ctx = context.Background()
		}
		helperEnv, err := a.PrepareAuth(ctx, repoURL, auth)
		if err != nil {
			return nil, nil, noop, err
		}
		if len(helperEnv) == 0 {
			return nil, nil, noop, errors.New("git authentication runtime returned no helper configuration")
		}
		env := sanitizedGitBaseEnv(os.Environ())
		env = append(env, "GIT_TERMINAL_PROMPT=0")
		env = append(env, helperEnv...)
		return env, nil, noop, nil
	}
	return a.buildAuthEnv(auth)
}

func (a *CLIAdapter) buildAuthEnv(auth AuthConfig) ([]string, []string, func(), error) {
	noop := func() {}
	if auth.TokenRef != nil && auth.SSHKeyRef != nil {
		return nil, nil, noop, errors.New("token_ref and ssh_key_ref are mutually exclusive")
	}

	env := sanitizedGitBaseEnv(os.Environ())
	env = append(env, "GIT_TERMINAL_PROMPT=0")
	lookup := a.lookupEnvFunc()

	tokenEnv, secrets, err := gitTokenEnv(auth.TokenRef, lookup)
	if err != nil {
		return nil, nil, noop, err
	}
	env = append(env, tokenEnv...)

	sshEnv, sshSecrets, cleanup, err := gitSSHEnv(auth.SSHKeyRef, lookup)
	if err != nil {
		return nil, nil, noop, err
	}
	secrets = append(secrets, sshSecrets...)
	env = append(env, sshEnv...)
	return env, secrets, cleanup, nil
}

func gitTokenEnv(tokenRef *string, lookup func(string) (string, bool)) ([]string, []string, error) {
	if tokenRef == nil {
		return nil, nil, nil
	}
	refName := strings.TrimSpace(*tokenRef)
	if refName == "" {
		return nil, nil, errors.New("token_ref environment variable name must not be empty")
	}
	token, ok := lookup(refName)
	if !ok || strings.TrimSpace(token) == "" {
		return nil, nil, fmt.Errorf("git token environment variable %q is not set or empty", refName)
	}
	basic := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + token))
	header := "Authorization: Basic " + basic
	secrets := []string{token, basic, header}
	env := []string{
		"GIT_CONFIG_COUNT=1",
		"GIT_CONFIG_KEY_0=http.extraHeader",
		"GIT_CONFIG_VALUE_0=" + header,
	}
	return env, secrets, nil
}

func gitSSHEnv(sshKeyRef *string, lookup func(string) (string, bool)) ([]string, []string, func(), error) {
	noop := func() {}
	if sshKeyRef == nil {
		return nil, nil, noop, nil
	}
	refName := strings.TrimSpace(*sshKeyRef)
	if refName == "" {
		return nil, nil, noop, errors.New("ssh_key_ref environment variable name must not be empty")
	}
	val, ok := lookup(refName)
	if !ok || strings.TrimSpace(val) == "" {
		return nil, nil, noop, fmt.Errorf("git ssh key environment variable %q is not set or empty", refName)
	}

	keyPath := strings.TrimSpace(val)
	var secrets []string
	cleanup := noop
	if strings.HasPrefix(keyPath, "-----BEGIN") {
		secrets = append(secrets, val, keyPath)
		writtenPath, writtenCleanup, err := writeTempSSHKey(val)
		if err != nil {
			return nil, nil, noop, err
		}
		keyPath = writtenPath
		cleanup = writtenCleanup
	}

	slashKeyPath := strings.ReplaceAll(filepath.ToSlash(keyPath), `"`, `\"`)
	sshCmd := fmt.Sprintf(`ssh -i "%s" -o IdentitiesOnly=yes -o BatchMode=yes -o StrictHostKeyChecking=accept-new`, slashKeyPath)
	return []string{"GIT_SSH_COMMAND=" + sshCmd}, secrets, cleanup, nil
}

func writeTempSSHKey(val string) (string, func(), error) {
	noop := func() {}
	tmpDir, err := os.MkdirTemp("", "sofa-ssh-*")
	if err != nil {
		return "", noop, fmt.Errorf("create temp ssh key directory: %w", err)
	}
	keyFilePath := filepath.Join(tmpDir, "id_key")
	f, err := os.OpenFile(keyFilePath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600) //nolint:gosec // G304: keyFilePath lives in a freshly created 0700 temp dir
	if err != nil {
		_ = os.RemoveAll(tmpDir)
		return "", noop, fmt.Errorf("create temp ssh key file: %w", err)
	}
	content := val
	if !strings.HasSuffix(content, "\n") {
		content += "\n"
	}
	_, writeErr := f.WriteString(content)
	closeErr := f.Close()
	if err := errors.Join(writeErr, closeErr); err != nil {
		_ = os.RemoveAll(tmpDir)
		return "", noop, fmt.Errorf("write temp ssh key file: %w", err)
	}
	if err := restrictPrivateKeyFile(keyFilePath); err != nil {
		_ = os.RemoveAll(tmpDir)
		return "", noop, fmt.Errorf("restrict temp ssh key permissions: %w", err)
	}
	cleanup := func() {
		_ = os.Remove(keyFilePath)
		_ = os.RemoveAll(tmpDir)
	}
	return keyFilePath, cleanup, nil
}

func sanitizedGitBaseEnv(environ []string) []string {
	out := make([]string, 0, len(environ))
	for _, kv := range environ {
		k, _, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		switch {
		case k == "GIT_TERMINAL_PROMPT",
			k == "GIT_CONFIG_COUNT",
			strings.HasPrefix(k, "GIT_CONFIG_KEY_"),
			strings.HasPrefix(k, "GIT_CONFIG_VALUE_"),
			k == "GIT_SSH_COMMAND",
			k == "GIT_DIR",
			k == "GIT_WORK_TREE",
			k == "GIT_INDEX_FILE":
			continue
		default:
			out = append(out, kv)
		}
	}
	return out
}

func redactSecrets(text string, secrets []string) string {
	out := text
	for _, s := range secrets {
		if s != "" {
			out = strings.ReplaceAll(out, s, "<redacted>")
		}
	}
	return out
}

type redactedError struct {
	err  error
	text string
}

func (e *redactedError) Error() string { return e.text }

func (e *redactedError) Unwrap() error { return e.err }

func redactError(err error, secrets []string) error {
	if err == nil {
		return nil
	}
	raw := err.Error()
	text := redactSecrets(raw, secrets)
	if text == raw {
		return err
	}
	return &redactedError{err: err, text: text}
}

func parseStatusPorcelainZ(raw []byte) ([]ChangedPath, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	tokens := bytes.Split(raw, []byte{0})
	var out []ChangedPath
	for i := 0; i < len(tokens); i++ {
		tok := tokens[i]
		if len(tok) == 0 {
			continue
		}
		if len(tok) < 4 || tok[2] != ' ' {
			return nil, fmt.Errorf("unexpected git status entry %q", string(tok))
		}
		x, y := tok[0], tok[1]
		entryPath := filepath.ToSlash(string(tok[3:]))
		cp := ChangedPath{
			Path:      entryPath,
			Untracked: x == '?' && y == '?',
		}
		if x == 'R' || x == 'C' || y == 'R' || y == 'C' {
			if i+1 >= len(tokens) {
				return nil, fmt.Errorf("missing origin path for rename/copy entry %q", entryPath)
			}
			i++
			cp.OldPath = filepath.ToSlash(string(tokens[i]))
		}
		out = append(out, cp)
	}
	return out, nil
}

func validateRepoURLForCLI(repoURL string) (string, error) {
	trimmed := strings.TrimSpace(repoURL)
	if trimmed == "" {
		return "", errors.New("repository url is required")
	}
	if strings.HasPrefix(trimmed, "-") {
		return "", fmt.Errorf("repository url %q must not start with '-'", trimmed)
	}
	if strings.IndexFunc(trimmed, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsControl(r)
	}) >= 0 {
		return "", errors.New("repository url must not contain whitespace or control characters")
	}
	if strings.Contains(trimmed, "://") {
		parsed, err := url.Parse(trimmed)
		if err != nil {
			return "", fmt.Errorf("invalid repository url: %w", err)
		}
		if parsed.User != nil {
			if _, hasPassword := parsed.User.Password(); hasPassword {
				return "", errors.New("repository url must not embed a password; use token_ref instead")
			}
		}
	}
	return trimmed, nil
}

func validateBranchForCLI(branch string) (string, error) {
	return NormalizeBranchName(branch)
}

func validateRemoteBranchPrefix(prefix string) (string, error) {
	if prefix == "" {
		return "", errors.New("branch prefix is required")
	}
	if !strings.HasSuffix(prefix, "/") {
		return "", fmt.Errorf("branch prefix %q must end with '/'", prefix)
	}
	if strings.HasPrefix(prefix, "-") {
		return "", fmt.Errorf("branch prefix %q must not start with '-'", prefix)
	}
	if strings.ContainsAny(prefix, "*?[]\\") {
		return "", fmt.Errorf("branch prefix %q contains prohibited glob characters", prefix)
	}
	if strings.TrimSpace(prefix) != prefix || strings.IndexFunc(prefix, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsControl(r)
	}) >= 0 {
		return "", fmt.Errorf("branch prefix %q must not contain whitespace or control characters", prefix)
	}
	base := strings.TrimSuffix(prefix, "/")
	if _, err := NormalizeBranchName(base); err != nil {
		return "", fmt.Errorf("invalid branch prefix %q: %w", prefix, err)
	}
	return prefix, nil
}

func validateRemoteBranchPrefixes(prefixes []string) ([]string, error) {
	clean := make([]string, 0, len(prefixes))
	seen := make(map[string]struct{}, len(prefixes))
	for _, prefix := range prefixes {
		valid, err := validateRemoteBranchPrefix(prefix)
		if err != nil {
			return nil, err
		}
		if _, ok := seen[valid]; ok {
			continue
		}
		seen[valid] = struct{}{}
		clean = append(clean, valid)
	}
	return clean, nil
}

func parseRemoteBranchesWithPrefixes(stdout string, prefixes []string) []string {
	seen := make(map[string]struct{})
	for _, rawLine := range strings.Split(stdout, "\n") {
		line := strings.TrimSuffix(rawLine, "\r")
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		branch, ok := strings.CutPrefix(fields[1], "refs/heads/")
		if !ok || branch == "" {
			continue
		}
		for _, prefix := range prefixes {
			if strings.HasPrefix(branch, prefix) {
				seen[branch] = struct{}{}
				break
			}
		}
	}
	out := make([]string, 0, len(seen))
	for branch := range seen {
		out = append(out, branch)
	}
	sort.Strings(out)
	return out
}

// ListRemoteBranchesWithPrefix lists remote branches whose names start with one of the exact
// trailing-slash branch prefixes. Prefixes are validated before use and matched strictly so a
// prefix such as "sofa/ckpt/run-1/" never matches "sofa/ckpt/run-10/".
func (a *CLIAdapter) ListRemoteBranchesWithPrefix(
	ctx context.Context, repoURL string, prefixes []string, auth AuthConfig,
) ([]string, error) {
	cleanURL, err := validateRepoURLForCLI(repoURL)
	if err != nil {
		return nil, err
	}
	cleanPrefixes, err := validateRemoteBranchPrefixes(prefixes)
	if err != nil {
		return nil, err
	}
	if len(cleanPrefixes) == 0 {
		return []string{}, nil
	}
	env, secrets, cleanup, err := a.buildAuthEnvCtx(ctx, cleanURL, auth)
	if err != nil {
		return nil, err
	}
	defer cleanup()

	callCtx, cancel := a.withRemoteBranchDeleteTimeout(ctx)
	defer cancel()
	args := make([]string, 0, 4+len(cleanPrefixes))
	args = append(args, "ls-remote", "--heads", "--", cleanURL)
	for _, prefix := range cleanPrefixes {
		args = append(args, fullBranchRef(prefix)+"*")
	}
	stdout, _, _, err := a.runRemoteGit(callCtx, "", env, secrets, args...)
	if err != nil {
		return nil, err
	}
	return parseRemoteBranchesWithPrefixes(stdout, cleanPrefixes), nil
}

func fullBranchRef(branch string) string {
	return "refs/heads/" + branch
}

func (a *CLIAdapter) runGit(ctx context.Context, workDir string, env []string, secrets []string, args ...string) (string, string, int, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return "", "", -1, err
	}
	if a != nil && a.runGitHook != nil {
		return a.runGitHook(ctx, workDir, env, secrets, args...)
	}
	if env == nil {
		env = append(sanitizedGitBaseEnv(os.Environ()), "GIT_TERMINAL_PROMPT=0")
	}
	cmd := exec.CommandContext(ctx, a.gitBin(), args...) //nolint:gosec // G204: vetted git subprocess with internal arguments
	configureGitCommand(cmd)
	cmd.Dir = workDir
	cmd.Env = env

	var stdoutBuf, stderrBuf bytes.Buffer
	cmd.Stdout = &stdoutBuf
	cmd.Stderr = &stderrBuf

	runErr := cmd.Run()
	stdoutStr := redactSecrets(stdoutBuf.String(), secrets)
	stderrStr := redactSecrets(stderrBuf.String(), secrets)
	if runErr == nil {
		return stdoutStr, stderrStr, 0, nil
	}

	exitCode := -1
	var exitErr *exec.ExitError
	if errors.As(runErr, &exitErr) {
		exitCode = exitErr.ExitCode()
	}
	if ctxErr := ctx.Err(); ctxErr != nil && !preserveWaitDelayOverDeadline(runErr, ctxErr) {
		if detail := strings.TrimSpace(stderrStr); detail != "" {
			return stdoutStr, stderrStr, exitCode, fmt.Errorf("git %s: %w (%s)", args[0], ctxErr, detail)
		}
		return stdoutStr, stderrStr, exitCode, fmt.Errorf("git %s: %w", args[0], ctxErr)
	}
	redactedRunErr := redactError(runErr, secrets)
	if detail := strings.TrimSpace(stderrStr); detail != "" {
		return stdoutStr, stderrStr, exitCode, fmt.Errorf("git %s: %w (%s)", args[0], redactedRunErr, detail)
	}
	return stdoutStr, stderrStr, exitCode, fmt.Errorf("git %s: %w", args[0], redactedRunErr)
}

// preserveWaitDelayOverDeadline reports whether cmd.Run's exec.ErrWaitDelay should survive an
// expired per-attempt deadline rather than being flattened to context.DeadlineExceeded.
func preserveWaitDelayOverDeadline(runErr, ctxErr error) bool {
	return errors.Is(ctxErr, context.DeadlineExceeded) && errors.Is(runErr, exec.ErrWaitDelay)
}

// objectFormatForSHA returns "sha256" for 64-char SHA-256 commit hashes and "" (Git default SHA-1) otherwise.
func objectFormatForSHA(sha string) string {
	if len(strings.TrimSpace(sha)) == 64 {
		return "sha256"
	}
	return ""
}

func isolatedRepoInitCommands(objectFormat string) [][]string {
	initCmd := []string{"init"}
	if objectFormat == "sha256" {
		initCmd = append(initCmd, "--object-format=sha256")
	}
	return [][]string{
		initCmd,
		{"config", "user.name", "sofa-worker"},
		{"config", "user.email", "sofa-worker@sofa.local"},
		{"config", "commit.gpgsign", "false"},
		{"config", "core.autocrlf", "false"},
	}
}

// isolatedBareRepoInitCommands is the minimal no-worktree repository used by the batch anchor
// path: anchors only need object transfer and ref updates, never a checkout.
func isolatedBareRepoInitCommands(objectFormat string) [][]string {
	initCmd := []string{"init", "--bare"}
	if objectFormat == "sha256" {
		initCmd = append(initCmd, "--object-format=sha256")
	}
	return [][]string{
		initCmd,
		{"config", "user.name", "sofa-worker"},
		{"config", "user.email", "sofa-worker@sofa.local"},
		{"config", "commit.gpgsign", "false"},
		{"config", "core.autocrlf", "false"},
	}
}

func (a *CLIAdapter) initIsolatedBareRepo(ctx context.Context, dir, objectFormat string, env []string, secrets []string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil { //nolint:gosec // G301: isolated git worktree must stay traversable by non-root sandbox users
		return fmt.Errorf("create bare git directory %q: %w", dir, err)
	}
	for _, args := range isolatedBareRepoInitCommands(objectFormat) {
		if _, _, _, err := a.runGit(ctx, dir, env, secrets, args...); err != nil {
			return err
		}
	}
	return nil
}

func (a *CLIAdapter) initIsolatedRepo(ctx context.Context, dir, objectFormat string, env []string, secrets []string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil { //nolint:gosec // G301: isolated git worktree must stay traversable by non-root sandbox users
		return fmt.Errorf("create git directory %q: %w", dir, err)
	}
	for _, args := range isolatedRepoInitCommands(objectFormat) {
		if _, _, _, err := a.runGit(ctx, dir, env, secrets, args...); err != nil {
			return err
		}
	}
	return nil
}

func (a *CLIAdapter) lsRemoteBranchSHA(ctx context.Context, repoURL, branch string, env []string, secrets []string) (string, error) {
	fullRef := fullBranchRef(branch)
	stdout, _, _, err := a.runRemoteGit(ctx, "", env, secrets, "ls-remote", repoURL, fullRef)
	if err != nil {
		return "", err
	}
	for _, line := range strings.Split(strings.TrimSpace(stdout), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[1] == fullRef {
			sha := strings.ToLower(fields[0])
			if !IsValidCommitSHA(sha) {
				return "", fmt.Errorf("unexpected commit sha %q for ref %q", fields[0], fullRef)
			}
			return sha, nil
		}
	}
	return "", nil
}

// ResolveBranchSHA resolves the remote tip commit SHA for branch using transient auth env vars.
func (a *CLIAdapter) ResolveBranchSHA(ctx context.Context, repoURL, branch string, auth AuthConfig) (string, error) {
	cleanURL, err := validateRepoURLForCLI(repoURL)
	if err != nil {
		return "", err
	}
	cleanBranch, err := validateBranchForCLI(branch)
	if err != nil {
		return "", err
	}
	env, secrets, cleanup, err := a.buildAuthEnvCtx(ctx, cleanURL, auth)
	if err != nil {
		return "", err
	}
	defer cleanup()

	sha, err := a.lsRemoteBranchSHA(ctx, cleanURL, cleanBranch, env, secrets)
	if err != nil {
		return "", err
	}
	if sha == "" {
		return "", fmt.Errorf("branch %q not found on repository", cleanBranch)
	}
	return sha, nil
}

// PrepareWorkspace initializes an isolated repository in destDir, fetches fetchBranch without
// adding a persistent remote, verifies pinSHA belongs to fetchBranch, and checks out work at pinSHA.
func (a *CLIAdapter) PrepareWorkspace(ctx context.Context, repoURL, fetchBranch, pinSHA, destDir string, auth AuthConfig) error {
	cleanURL, err := validateRepoURLForCLI(repoURL)
	if err != nil {
		return err
	}
	cleanBranch, err := validateBranchForCLI(fetchBranch)
	if err != nil {
		return err
	}
	if !IsValidCommitSHA(pinSHA) {
		return fmt.Errorf("%w: %q", ErrInvalidBaseSHA, pinSHA)
	}
	if strings.TrimSpace(destDir) == "" {
		return errors.New("destination workspace directory is required")
	}

	env, secrets, cleanup, err := a.buildAuthEnvCtx(ctx, cleanURL, auth)
	if err != nil {
		return err
	}
	defer cleanup()

	if err := a.initIsolatedRepo(ctx, destDir, objectFormatForSHA(pinSHA), env, secrets); err != nil {
		return err
	}

	refspec := "+" + fullBranchRef(cleanBranch) + ":refs/remotes/sofa/base"
	if _, _, _, err := a.runRemoteGit(ctx, destDir, env, secrets, "fetch", "--no-tags", cleanURL, refspec); err != nil {
		return err
	}

	objType, _, _, err := a.runGit(ctx, destDir, env, secrets, "cat-file", "-t", pinSHA)
	if err != nil || strings.TrimSpace(objType) != "commit" {
		return fmt.Errorf("pinned sha %s is not a valid commit in fetched branch %q", pinSHA, cleanBranch)
	}

	if _, _, code, err := a.runGit(ctx, destDir, env, secrets, "merge-base", "--is-ancestor", pinSHA, "refs/remotes/sofa/base"); err != nil {
		if code == 1 {
			return fmt.Errorf("pinned sha %s is not an ancestor of branch %q", pinSHA, cleanBranch)
		}
		return err
	}

	if _, _, _, err := a.runGit(ctx, destDir, env, secrets, "checkout", "-B", "work", pinSHA); err != nil {
		return err
	}
	return nil
}

// HeadSHA resolves and validates the 40-character lowercase hex HEAD commit SHA of workspaceDir.
func (a *CLIAdapter) HeadSHA(ctx context.Context, workspaceDir string) (string, error) {
	if strings.TrimSpace(workspaceDir) == "" {
		return "", errors.New("workspace directory is required")
	}
	stdout, _, _, err := a.runGit(ctx, workspaceDir, nil, nil, "rev-parse", "HEAD")
	if err != nil {
		return "", err
	}
	sha := strings.ToLower(strings.TrimSpace(stdout))
	if !IsValidCommitSHA(sha) {
		return "", fmt.Errorf("unexpected HEAD sha %q", strings.TrimSpace(stdout))
	}
	return sha, nil
}

// StatusPaths inspects workspaceDir using NUL-delimited porcelain status output.
func (a *CLIAdapter) StatusPaths(ctx context.Context, workspaceDir string) ([]ChangedPath, error) {
	if strings.TrimSpace(workspaceDir) == "" {
		return nil, errors.New("workspace directory is required")
	}
	stdout, _, _, err := a.runGit(ctx, workspaceDir, nil, nil, "-c", "core.quotepath=false", "status", "--porcelain=v1", "-z", "-uall")
	if err != nil {
		return nil, err
	}
	return parseStatusPorcelainZ([]byte(stdout))
}

// SetExecutableMode stages the given workspace-relative paths and records their executable bit in
// the Git index. Host filesystems such as Windows cannot express the POSIX executable bit, so the
// index mode is the only durable source of truth until a commit materializes it as 100755/100644.
func (a *CLIAdapter) SetExecutableMode(ctx context.Context, workspaceDir string, paths []string, executable bool) error {
	if strings.TrimSpace(workspaceDir) == "" {
		return errors.New("workspace directory is required")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	cleanPaths, err := normalizeWorkspaceRelPaths(paths)
	if err != nil {
		return err
	}
	if len(cleanPaths) == 0 {
		return errors.New("at least one workspace path is required")
	}
	staged := append([]string{"add", "--"}, cleanPaths...)
	if _, _, _, err := a.runGit(ctx, workspaceDir, nil, nil, staged...); err != nil {
		return fmt.Errorf("git chmod stage paths: %w", err)
	}
	mode := "--chmod=-x"
	if executable {
		mode = "--chmod=+x"
	}
	chmodded := append([]string{"update-index", mode, "--"}, cleanPaths...)
	if _, _, _, err := a.runGit(ctx, workspaceDir, nil, nil, chmodded...); err != nil {
		return fmt.Errorf("git chmod update index: %w", err)
	}
	return nil
}

// SetExecutableMode satisfies ExecutableModeSetter.
var _ ExecutableModeSetter = (*CLIAdapter)(nil)

// normalizeWorkspaceRelPaths validates and de-duplicates caller-supplied workspace paths. Unlike
// validateWorkspaceRelPath it refuses to normalize: anything that is not already canonical (`./x`,
// `a//b`, `a/../b`) is rejected so a host tool cannot smuggle a path that later resolves elsewhere.
func normalizeWorkspaceRelPaths(paths []string) ([]string, error) {
	seen := make(map[string]struct{}, len(paths))
	clean := make([]string, 0, len(paths))
	for _, raw := range paths {
		rel, err := validateStrictWorkspaceRelPath(raw)
		if err != nil {
			return nil, err
		}
		if _, dup := seen[rel]; dup {
			continue
		}
		seen[rel] = struct{}{}
		clean = append(clean, rel)
	}
	return clean, nil
}

// stageAllPreservingExecutableModes runs `git add -A` while keeping every executable bit already
// recorded in the index. On POSIX hosts re-adding a file whose worktree mode is 0644 would reset a
// recorded 100755 back to 100644, and on Windows the executable bit only ever lives in the index, so
// the modes must be re-applied after every full stage to survive checkpoint and boundary commits.
func (a *CLIAdapter) stageAllPreservingExecutableModes(ctx context.Context, workspaceDir string, env, secrets []string) error {
	// The guard runs before `git add -A` so a runaway build output or generated corpus is rejected
	// while the index is still untouched, instead of producing a giant commit that can never push.
	if err := a.ValidateWorkspaceLimits(ctx, workspaceDir); err != nil {
		return err
	}
	executable, err := a.indexExecutablePaths(ctx, workspaceDir, env, secrets)
	if err != nil {
		return err
	}
	if _, _, _, err := a.runGit(ctx, workspaceDir, env, secrets, "add", "-A"); err != nil {
		return err
	}
	if len(executable) == 0 {
		return nil
	}
	cached, err := a.indexCachedPaths(ctx, workspaceDir, env, secrets)
	if err != nil {
		return err
	}
	existing := executable[:0]
	for _, rel := range executable {
		if _, ok := cached[rel]; ok {
			existing = append(existing, rel)
		}
	}
	if len(existing) == 0 {
		return nil
	}
	args := append([]string{"update-index", "--chmod=+x", "--"}, existing...)
	_, _, _, err = a.runGit(ctx, workspaceDir, env, secrets, args...)
	return err
}

func (a *CLIAdapter) stagePathsPreservingExecutableModes(
	ctx context.Context,
	workspaceDir string,
	paths []string,
	env, secrets []string,
) error {
	return a.stagePathsPreservingExecutableModesWithEphemeral(ctx, workspaceDir, paths, env, secrets, nil)
}

func (a *CLIAdapter) stagePathsPreservingExecutableModesWithEphemeral(
	ctx context.Context,
	workspaceDir string,
	paths []string,
	env, secrets, ephemeralGlobs []string,
) error {
	if len(paths) == 0 {
		return nil
	}
	if err := a.validateWorkspaceLimits(ctx, workspaceDir, ephemeralGlobs); err != nil {
		return err
	}
	executable, err := a.indexExecutablePaths(ctx, workspaceDir, env, secrets)
	if err != nil {
		return err
	}
	args := append([]string{"add", "-A", "--"}, paths...)
	if _, _, _, err := a.runGit(ctx, workspaceDir, env, secrets, args...); err != nil {
		return err
	}
	if len(executable) == 0 {
		return nil
	}
	cached, err := a.indexCachedPaths(ctx, workspaceDir, env, secrets)
	if err != nil {
		return err
	}
	existing := executable[:0]
	for _, rel := range executable {
		if _, ok := cached[rel]; ok {
			existing = append(existing, rel)
		}
	}
	if len(existing) == 0 {
		return nil
	}
	updateArgs := append([]string{"update-index", "--chmod=+x", "--"}, existing...)
	_, _, _, err = a.runGit(ctx, workspaceDir, env, secrets, updateArgs...)
	return err
}

// indexExecutablePaths lists the index paths currently recorded with mode 100755.
func (a *CLIAdapter) indexExecutablePaths(ctx context.Context, workspaceDir string, env, secrets []string) ([]string, error) {
	stdout, _, _, err := a.runGit(ctx, workspaceDir, env, secrets, "-c", "core.quotepath=false", "ls-files", "--stage", "-z")
	if err != nil {
		return nil, err
	}
	var paths []string
	for _, entry := range strings.Split(stdout, "\x00") {
		if entry == "" {
			continue
		}
		meta, rel, ok := strings.Cut(entry, "\t")
		if !ok {
			continue
		}
		fields := strings.Fields(meta)
		if len(fields) == 0 || fields[0] != "100755" {
			continue
		}
		paths = append(paths, rel)
	}
	return paths, nil
}

// indexCachedPaths returns the set of paths currently present in the index.
func (a *CLIAdapter) indexCachedPaths(ctx context.Context, workspaceDir string, env, secrets []string) (map[string]struct{}, error) {
	stdout, _, _, err := a.runGit(ctx, workspaceDir, env, secrets, "-c", "core.quotepath=false", "ls-files", "--cached", "-z")
	if err != nil {
		return nil, err
	}
	cached := make(map[string]struct{})
	for _, rel := range strings.Split(stdout, "\x00") {
		if rel != "" {
			cached[rel] = struct{}{}
		}
	}
	return cached, nil
}

// CommitQCBoundary materializes the current worktree of workspaceDir as a local commit tagged with
// the QC round, so the host owns a deterministic `git reset --hard` target for the exact pre-round
// state, including uncommitted Work changes.
//
// The commit is local bookkeeping only. The returned QCBoundary carries both the anchor and the
// pre-round HEAD: the matching restore rewinds the branch pointer back to the pre-round HEAD, so the
// synthetic boundary commit is unreachable and can never reach the remote checkpoint branch or the
// squashed work branch.
//
// A clean worktree produces no commit and returns the current HEAD SHA as its own anchor. Ignored
// paths are never swept into the commit: `git add -A` honors .gitignore and is never forced.
func (a *CLIAdapter) CommitQCBoundary(ctx context.Context, workspaceDir string, round int) (QCBoundary, error) {
	if strings.TrimSpace(workspaceDir) == "" {
		return QCBoundary{}, errors.New("workspace directory is required")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	preHead, err := a.HeadSHA(ctx, workspaceDir)
	if err != nil {
		return QCBoundary{}, fmt.Errorf("git qc boundary commit: %w", err)
	}
	changed, err := a.StatusPaths(ctx, workspaceDir)
	if err != nil {
		return QCBoundary{}, fmt.Errorf("git qc boundary commit: %w", err)
	}
	if len(changed) == 0 {
		return QCBoundary{Anchor: preHead, PreHead: preHead}, nil
	}
	if addErr := a.stageAllPreservingExecutableModes(ctx, workspaceDir, nil, nil); addErr != nil {
		return QCBoundary{}, fmt.Errorf("git qc boundary commit: stage worktree: %w", addErr)
	}
	// Deterministic -c identity overrides keep the boundary commit working on hosts without any
	// global Git identity configured, and --no-verify skips user hooks.
	args := []string{
		"-c", "user.name=sofa-worker",
		"-c", "user.email=sofa-worker@sofa.local",
		"-c", "commit.gpgsign=false",
		"commit", "--no-verify", "-m", fmt.Sprintf("sofa qc boundary round %d", round),
	}
	if _, _, _, commitErr := a.runGit(ctx, workspaceDir, nil, nil, args...); commitErr != nil {
		return QCBoundary{}, fmt.Errorf("git qc boundary commit: commit worktree: %w", commitErr)
	}
	anchor, headErr := a.HeadSHA(ctx, workspaceDir)
	if headErr != nil {
		return QCBoundary{}, fmt.Errorf("git qc boundary commit: %w", headErr)
	}
	return QCBoundary{Anchor: anchor, PreHead: preHead, Synthetic: true}, nil
}

// RestoreWorkspaceToCommit reverts tracked edits and removes untracked non-ignored paths in
// workspaceDir down to boundary.Anchor, returning the sorted, de-duplicated workspace-relative paths
// that were reverted. When the boundary is a synthetic commit the restore then rewinds the branch
// pointer back to boundary.PreHead, leaving the pre-round worktree (including uncommitted Work
// changes) in the index and the boundary commit unreachable.
//
// Ignored-cache preservation is part of the contract: the clean step is `git clean -fd` only, never
// `-x`/`-X`, and the reported status is collected without --ignored, so `.gitignore`d build and test
// caches written by QC tooling survive the restore.
//
// The restore is verified rather than assumed: `git clean -fd` deliberately skips an untracked nested
// repository, so any path that survives the restore is reported as a failure instead of being listed
// as reverted.
func (a *CLIAdapter) RestoreWorkspaceToCommit(ctx context.Context, workspaceDir string, boundary QCBoundary) ([]string, error) {
	if strings.TrimSpace(workspaceDir) == "" {
		return nil, errors.New("workspace directory is required")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if !IsValidCommitSHA(boundary.Anchor) {
		return nil, fmt.Errorf("git qc workspace restore: %w: %q", ErrInvalidBaseSHA, boundary.Anchor)
	}
	// Report the paths the window changed before the reset erases them. Filenames are used verbatim:
	// Git filenames may legitimately begin or end with a space, so any trimming would merge or alter
	// distinct path identities.
	restored, err := a.qcRevertedPaths(ctx, workspaceDir, boundary.Anchor)
	if err != nil {
		return nil, err
	}
	if _, _, _, resetErr := a.runGit(ctx, workspaceDir, nil, nil, "reset", "--hard", boundary.Anchor); resetErr != nil {
		return nil, fmt.Errorf("git qc workspace restore: reset --hard %s: %w", boundary.Anchor, resetErr)
	}
	if _, _, _, cleanErr := a.runGit(ctx, workspaceDir, nil, nil, "clean", "-fd"); cleanErr != nil {
		return nil, fmt.Errorf("git qc workspace restore: clean: %w", cleanErr)
	}
	leftovers, err := a.StatusPaths(ctx, workspaceDir)
	if err != nil {
		return nil, fmt.Errorf("git qc workspace restore: verify: %w", err)
	}
	if len(leftovers) > 0 {
		return nil, fmt.Errorf("git qc workspace restore: %d workspace path(s) survived the reset --hard + clean -fd: %s",
			len(leftovers), strings.Join(changedPathNames(leftovers), ", "))
	}
	// Keep the synthetic anchor out of the published ancestry. The soft rewind preserves the index
	// and worktree, so the pre-round Work state - including its untracked files - is what the next
	// checkpoint publishes.
	if boundary.Synthetic {
		if !IsValidCommitSHA(boundary.PreHead) {
			return nil, fmt.Errorf("git qc workspace restore: pre-round head: %w: %q", ErrInvalidBaseSHA, boundary.PreHead)
		}
		if _, _, _, rewindErr := a.runGit(ctx, workspaceDir, nil, nil, "reset", "--soft", boundary.PreHead); rewindErr != nil {
			return nil, fmt.Errorf("git qc workspace restore: reset --soft %s: %w", boundary.PreHead, rewindErr)
		}
		head, headErr := a.HeadSHA(ctx, workspaceDir)
		if headErr != nil {
			return nil, fmt.Errorf("git qc workspace restore: %w", headErr)
		}
		if head != boundary.PreHead {
			return nil, fmt.Errorf("git qc workspace restore: head %s did not rewind to the pre-round head %s", head, boundary.PreHead)
		}
	}
	sort.Strings(restored)
	return restored, nil
}

// qcRevertedPaths lists the workspace-relative paths one audited window changed: the dirty worktree
// entries plus, when the window itself committed, everything that differs from the boundary anchor.
func (a *CLIAdapter) qcRevertedPaths(ctx context.Context, workspaceDir, anchor string) ([]string, error) {
	changed, err := a.StatusPaths(ctx, workspaceDir)
	if err != nil {
		return nil, fmt.Errorf("git qc workspace restore: %w", err)
	}
	seen := make(map[string]struct{}, len(changed))
	restored := make([]string, 0, len(changed))
	add := func(path string) {
		if path == "" {
			return
		}
		if _, dup := seen[path]; dup {
			return
		}
		seen[path] = struct{}{}
		restored = append(restored, path)
	}
	for _, item := range changed {
		add(item.Path)
		add(item.OldPath)
	}
	head, headErr := a.HeadSHA(ctx, workspaceDir)
	if headErr != nil {
		return nil, fmt.Errorf("git qc workspace restore: %w", headErr)
	}
	if !strings.EqualFold(head, anchor) {
		stdout, _, _, diffErr := a.runGit(ctx, workspaceDir, nil, nil,
			"-c", "core.quotepath=false", "diff", "--name-only", "-z", anchor, head)
		if diffErr != nil {
			return nil, fmt.Errorf("git qc workspace restore: diff %s..%s: %w", anchor, head, diffErr)
		}
		for _, path := range parseNulSeparatedPaths(stdout) {
			add(path)
		}
	}
	sort.Strings(restored)
	return restored, nil
}

// changedPathNames renders the path identities of status entries without altering their bytes.
func changedPathNames(entries []ChangedPath) []string {
	names := make([]string, 0, len(entries))
	for _, item := range entries {
		names = append(names, item.Path)
	}
	sort.Strings(names)
	return names
}

// RevertPaths restores unauthorized tracked paths to HEAD and safely removes unauthorized
// newly staged or untracked files inside workspaceDir while preserving all other changes.
func (a *CLIAdapter) RevertPaths(ctx context.Context, workspaceDir string, paths []string) error {
	if len(paths) == 0 {
		return nil
	}
	if strings.TrimSpace(workspaceDir) == "" {
		return errors.New("workspace directory is required")
	}

	cleanPaths, err := cleanRevertPaths(paths)
	if err != nil {
		return err
	}

	var headBacked []string
	var stagedNew []string
	var removeFiles []string
	for _, rel := range cleanPaths {
		headExists, staged, err := a.classifyRevertPath(ctx, workspaceDir, rel)
		if err != nil {
			return err
		}
		if headExists {
			headBacked = append(headBacked, rel)
			continue
		}
		if staged {
			stagedNew = append(stagedNew, rel)
		}
		removeFiles = append(removeFiles, rel)
	}

	return a.applyRevertPaths(ctx, workspaceDir, headBacked, stagedNew, removeFiles)
}

func cleanRevertPaths(paths []string) ([]string, error) {
	seen := make(map[string]struct{}, len(paths))
	cleanPaths := make([]string, 0, len(paths))
	for _, raw := range paths {
		rel, err := validateWorkspaceRelPath(raw)
		if err != nil {
			return nil, err
		}
		if _, dup := seen[rel]; dup {
			continue
		}
		seen[rel] = struct{}{}
		cleanPaths = append(cleanPaths, rel)
	}
	sort.Strings(cleanPaths)
	return cleanPaths, nil
}

// classifyRevertPath reports whether rel exists at HEAD and whether it is newly staged.
func (a *CLIAdapter) classifyRevertPath(ctx context.Context, workspaceDir, rel string) (bool, bool, error) {
	_, _, headCode, headErr := a.runGit(ctx, workspaceDir, nil, nil, "cat-file", "-e", "HEAD:"+rel)
	if headErr == nil && headCode == 0 {
		return true, false, nil
	}
	if headCode != 128 && headCode != 1 && headErr != nil {
		// Check whether HEAD itself exists; if git failed for context/exec reasons, propagate.
		if ctx != nil && ctx.Err() != nil {
			return false, false, ctx.Err()
		}
	}
	_, _, idxCode, _ := a.runGit(ctx, workspaceDir, nil, nil, "ls-files", "--error-unmatch", "--", rel)
	return false, idxCode == 0, nil
}

func (a *CLIAdapter) applyRevertPaths(ctx context.Context, workspaceDir string, headBacked, stagedNew, removeFiles []string) error {
	if len(stagedNew) > 0 {
		args := append([]string{"reset", "HEAD", "--"}, stagedNew...)
		if _, _, _, err := a.runGit(ctx, workspaceDir, nil, nil, args...); err != nil {
			return err
		}
	}
	if len(headBacked) > 0 {
		args := append([]string{"checkout", "HEAD", "--"}, headBacked...)
		if _, _, _, err := a.runGit(ctx, workspaceDir, nil, nil, args...); err != nil {
			return err
		}
	}
	if len(removeFiles) == 0 {
		return nil
	}

	root, err := os.OpenRoot(workspaceDir)
	if err != nil {
		return fmt.Errorf("open workspace root %q: %w", workspaceDir, err)
	}
	defer func() { _ = root.Close() }()

	for _, rel := range removeFiles {
		if err := removePathInRoot(root, rel); err != nil {
			return fmt.Errorf("remove unauthorized path %q: %w", rel, err)
		}
		pruneEmptyParentsInRoot(root, path.Dir(rel))
	}
	return nil
}

func removePathInRoot(root *os.Root, rel string) error {
	info, err := root.Lstat(rel)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	if info.Mode()&fs.ModeSymlink != 0 || !info.IsDir() {
		if err := root.Remove(rel); err != nil && !errors.Is(err, fs.ErrNotExist) {
			if info.Mode()&fs.ModeSymlink == 0 {
				_ = root.Chmod(rel, 0o600)
				if retryErr := root.Remove(rel); retryErr == nil || errors.Is(retryErr, fs.ErrNotExist) {
					return nil
				}
			}
			return err
		}
		return nil
	}

	dirFile, err := root.Open(rel)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	names, readErr := dirFile.Readdirnames(-1)
	closeErr := dirFile.Close()
	if err := errors.Join(readErr, closeErr); err != nil {
		return err
	}
	for _, name := range names {
		if err := removePathInRoot(root, path.Join(rel, name)); err != nil {
			return err
		}
	}
	if err := root.Remove(rel); err != nil && !errors.Is(err, fs.ErrNotExist) {
		_ = root.Chmod(rel, 0o700)
		if retryErr := root.Remove(rel); retryErr == nil || errors.Is(retryErr, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	return nil
}

// validateWorkspaceRelPath normalizes one workspace-relative POSIX path and rejects anything that
// could escape the workspace or tamper with Git metadata.
func validateWorkspaceRelPath(raw string) (string, error) {
	if strings.TrimSpace(raw) == "" {
		return "", errors.New("workspace path must not be empty")
	}
	if strings.ContainsRune(raw, 0) {
		return "", fmt.Errorf("workspace path %q must not contain NUL", raw)
	}
	if strings.Contains(raw, `\`) {
		return "", fmt.Errorf("workspace path %q must use '/' separators", raw)
	}
	if strings.HasPrefix(raw, "/") || (len(raw) >= 2 && isASCIIAlpha(raw[0]) && raw[1] == ':') {
		return "", fmt.Errorf("workspace path %q must be relative", raw)
	}
	cleaned := path.Clean(raw)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return "", fmt.Errorf("workspace path %q escapes workspace", raw)
	}
	first, _, _ := strings.Cut(cleaned, "/")
	if strings.EqualFold(first, ".git") {
		return "", fmt.Errorf("workspace path %q must not target .git", raw)
	}
	return cleaned, nil
}

func validateStrictWorkspaceRelPath(raw string) (string, error) {
	rel, err := validateWorkspaceRelPath(raw)
	if err != nil {
		return "", err
	}
	if strings.ContainsRune(raw, ':') {
		return "", fmt.Errorf("workspace path %q must not contain ':'", raw)
	}
	if rel != raw {
		return "", fmt.Errorf("workspace path %q must be normalized", raw)
	}
	for _, segment := range strings.Split(rel, "/") {
		if strings.EqualFold(segment, ".git") {
			return "", fmt.Errorf("workspace path %q must not target .git", raw)
		}
	}
	return rel, nil
}

func pruneEmptyParentsInRoot(root *os.Root, dir string) {
	for dir != "." && dir != "" && dir != ".git" && !strings.HasPrefix(dir, ".git/") {
		if err := root.Remove(dir); err != nil {
			return
		}
		dir = path.Dir(dir)
	}
}

// CommitAllAndPush stages all workspace changes, commits if non-empty against HEAD, and pushes
// HEAD to remoteBranch on repoURL. When Ledger is configured, remoteBranch must already be registered.
func (a *CLIAdapter) CommitAllAndPush(ctx context.Context, workspaceDir, repoURL, remoteBranch, message string, auth AuthConfig) (string, bool, error) {
	return a.commitAllAndPush(ctx, workspaceDir, repoURL, remoteBranch, message, auth, nil)
}

// CommitAllAndPushExcluding stages and publishes ordinary workspace changes while strictly
// excluding changes matched by ephemeralGlobs. Ephemeral paths never enter the commit, including
// pre-existing tracked files modified in place or paths that were already staged before the call.
func (a *CLIAdapter) CommitAllAndPushExcluding(
	ctx context.Context,
	workspaceDir, repoURL, remoteBranch, message string,
	auth AuthConfig,
	ephemeralGlobs []string,
) (string, bool, error) {
	return a.commitAllAndPush(ctx, workspaceDir, repoURL, remoteBranch, message, auth, ephemeralGlobs)
}

func (a *CLIAdapter) commitAllAndPush(
	ctx context.Context,
	workspaceDir, repoURL, remoteBranch, message string,
	auth AuthConfig,
	ephemeralGlobs []string,
) (string, bool, error) {
	if strings.TrimSpace(workspaceDir) == "" {
		return "", false, errors.New("workspace directory is required")
	}
	cleanURL, err := validateRepoURLForCLI(repoURL)
	if err != nil {
		return "", false, err
	}
	cleanBranch, err := validateBranchForCLI(remoteBranch)
	if err != nil {
		return "", false, err
	}
	if a.Ledger != nil {
		if err := a.Ledger.EnsureRegistered(cleanURL, cleanBranch); err != nil {
			return "", false, err
		}
	}

	env, secrets, cleanup, err := a.buildAuthEnvCtx(ctx, cleanURL, auth)
	if err != nil {
		return "", false, err
	}
	defer cleanup()

	if len(ephemeralGlobs) == 0 {
		if err := a.stageAllPreservingExecutableModes(ctx, workspaceDir, env, secrets); err != nil {
			return "", false, err
		}
	} else if err := a.stagePersistentChangesExcludingEphemeral(ctx, workspaceDir, env, secrets, ephemeralGlobs); err != nil {
		return "", false, err
	}

	_, _, diffCode, diffErr := a.runGit(ctx, workspaceDir, env, secrets, "diff", "--cached", "--quiet")
	committed := false
	switch diffCode {
	case 0:
		// No staged changes against HEAD; push existing HEAD to ensure remote branch exists.
	case 1:
		commitMsg := strings.TrimSpace(message)
		if commitMsg == "" {
			commitMsg = "sofa checkpoint"
		}
		if _, _, _, err := a.runGit(ctx, workspaceDir, env, secrets, "commit", "-m", commitMsg); err != nil {
			return "", false, err
		}
		committed = true
	default:
		return "", false, diffErr
	}

	headOut, _, _, err := a.runGit(ctx, workspaceDir, env, secrets, "rev-parse", "HEAD")
	if err != nil {
		return "", false, err
	}
	newSHA := strings.TrimSpace(headOut)
	if !IsValidCommitSHA(newSHA) {
		return "", false, fmt.Errorf("unexpected HEAD sha %q", newSHA)
	}

	refspec := "HEAD:" + fullBranchRef(cleanBranch)
	if _, _, _, err := a.runRemoteGit(ctx, workspaceDir, env, secrets, "push", cleanURL, refspec); err != nil {
		return "", false, err
	}
	return newSHA, committed, nil
}

func (a *CLIAdapter) stagePersistentChangesExcludingEphemeral(
	ctx context.Context,
	workspaceDir string,
	env, secrets, ephemeralGlobs []string,
) error {
	changed, err := a.StatusPaths(ctx, workspaceDir)
	if err != nil {
		return err
	}
	safeGlobs, err := validateSafeEphemeralGlobs(ephemeralGlobs)
	if err != nil {
		return err
	}
	if len(safeGlobs) == 0 {
		return a.stageAllPreservingExecutableModes(ctx, workspaceDir, env, secrets)
	}
	stageSet := make(map[string]struct{}, len(changed))
	excludedSet := make(map[string]struct{}, len(changed))
	for _, entry := range changed {
		for _, raw := range []string{entry.Path, entry.OldPath} {
			cleaned := cleanRelPOSIXPath(raw)
			if cleaned == "" {
				continue
			}
			if matchesAnyGlob(cleaned, safeGlobs) {
				excludedSet[cleaned] = struct{}{}
				continue
			}
			stageSet[cleaned] = struct{}{}
		}
	}
	if err := a.stagePathsPreservingExecutableModesWithEphemeral(ctx, workspaceDir, sortedPathSet(stageSet), env, secrets, safeGlobs); err != nil {
		return err
	}
	return a.unstageExcludedPaths(ctx, workspaceDir, env, secrets, sortedPathSet(excludedSet))
}

func sortedPathSet(set map[string]struct{}) []string {
	if len(set) == 0 {
		return nil
	}
	paths := make([]string, 0, len(set))
	for p := range set {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	return paths
}

func (a *CLIAdapter) unstageExcludedPaths(
	ctx context.Context,
	workspaceDir string,
	env, secrets, excluded []string,
) error {
	if len(excluded) == 0 {
		return nil
	}
	cached, err := a.indexCachedPaths(ctx, workspaceDir, env, secrets)
	if err != nil {
		return err
	}
	headPaths := make(map[string]struct{})
	if stdout, _, _, headErr := a.runGit(ctx, workspaceDir, env, secrets, "-c", "core.quotepath=false", "ls-tree", "-r", "--name-only", "-z", "HEAD"); headErr == nil {
		for _, rel := range strings.Split(stdout, "\x00") {
			if rel != "" {
				headPaths[rel] = struct{}{}
			}
		}
	}
	var resetPaths, removePaths []string
	for _, rel := range excluded {
		if _, inHead := headPaths[rel]; inHead {
			resetPaths = append(resetPaths, rel)
			continue
		}
		if _, inIndex := cached[rel]; inIndex {
			removePaths = append(removePaths, rel)
		}
	}
	if len(resetPaths) > 0 {
		args := append([]string{"reset", "-q", "HEAD", "--"}, resetPaths...)
		if _, _, _, err := a.runGit(ctx, workspaceDir, env, secrets, args...); err != nil {
			return err
		}
	}
	if len(removePaths) > 0 {
		args := append([]string{"rm", "--cached", "-q", "--ignore-unmatch", "--"}, removePaths...)
		if _, _, _, err := a.runGit(ctx, workspaceDir, env, secrets, args...); err != nil {
			return err
		}
	}
	return nil
}

// PushCommit pushes commitSHA from workspaceDir to remoteBranch on repoURL.
// When Ledger is configured, remoteBranch must already be registered.
// When expectedOldRemoteSHA is non-empty, --force-with-lease protects against concurrent remote advances.
func (a *CLIAdapter) PushCommit(ctx context.Context, workspaceDir, repoURL, remoteBranch, commitSHA, expectedOldRemoteSHA string, auth AuthConfig) error {
	if strings.TrimSpace(workspaceDir) == "" {
		return errors.New("workspace directory is required")
	}
	cleanURL, err := validateRepoURLForCLI(repoURL)
	if err != nil {
		return err
	}
	cleanBranch, err := validateBranchForCLI(remoteBranch)
	if err != nil {
		return err
	}
	if !IsValidCommitSHA(commitSHA) {
		return fmt.Errorf("%w: commit_sha %q", ErrInvalidBaseSHA, commitSHA)
	}
	if expectedOldRemoteSHA != "" && !IsValidCommitSHA(expectedOldRemoteSHA) {
		return fmt.Errorf("%w: expected_old_remote_sha %q", ErrInvalidBaseSHA, expectedOldRemoteSHA)
	}
	if a.Ledger != nil {
		if err := a.Ledger.EnsureRegistered(cleanURL, cleanBranch); err != nil {
			return err
		}
	}

	env, secrets, cleanup, err := a.buildAuthEnvCtx(ctx, cleanURL, auth)
	if err != nil {
		return err
	}
	defer cleanup()

	fullRef := fullBranchRef(cleanBranch)
	refspec := commitSHA + ":" + fullRef
	args := []string{"push"}
	if expectedOldRemoteSHA != "" {
		args = append(args, fmt.Sprintf("--force-with-lease=%s:%s", fullRef, expectedOldRemoteSHA))
	}
	args = append(args, cleanURL, refspec)
	_, _, _, err = a.runRemoteGit(ctx, workspaceDir, env, secrets, args...)
	return err
}

// BranchAnchorSpec pins one already published commit under one managed branch. It is the wire
// shape a RunActor/CLI caller submits when it needs a reused commit to stay reachable.
//
// ExpectedOldSHA turns the publication into a compare-and-swap. An anchor is created once per
// (run, node) and then only ever moved by a ledger-authorised epoch advance, which can point at a
// commit that is not a descendant of the current tip; a plain git push rejects such a
// non-fast-forward move and would fail the Run. Supplying the tip the ledger authorised the move
// from lets the push use --force-with-lease, so the move succeeds while a concurrent, unrecorded
// advance of the same ref still loses. An empty value means "create only".
type BranchAnchorSpec struct {
	CommitSHA      string `json:"commit_sha"`
	TargetBranch   string `json:"target_branch"`
	ExpectedOldSHA string `json:"expected_old_sha,omitempty"`
}

// AnchorBranchAtCommit pins commitSHA under targetBranch on repoURL. expectedOldSHA may be empty;
// when set it is the remote tip this caller was authorised to move.
func (a *CLIAdapter) AnchorBranchAtCommit(ctx context.Context, repoURL, commitSHA, targetBranch, expectedOldSHA string, auth AuthConfig) error {
	return a.AnchorBranchesAtCommits(ctx, repoURL, []BranchAnchorSpec{{
		CommitSHA:      commitSHA,
		TargetBranch:   targetBranch,
		ExpectedOldSHA: expectedOldSHA,
	}}, auth)
}

// AnchorBranchesAtCommits pins many commits under managed branches using exactly one temporary
// repository, one deduped depth-1 fetch and one multi-refspec push. Anchors are the anti-GC
// mechanism that keeps a diverged Run's reused commits reachable after its parent Run (and every
// `sofa/work` / `sofa/ckpt` ref of that parent) is deleted.
func (a *CLIAdapter) AnchorBranchesAtCommits(ctx context.Context, repoURL string, specs []BranchAnchorSpec, auth AuthConfig) error {
	cleanURL, err := validateRepoURLForCLI(repoURL)
	if err != nil {
		return err
	}
	uniqueSHAs, pairs, err := planBranchAnchors(specs)
	if err != nil {
		return err
	}
	if len(pairs) == 0 {
		return nil
	}

	// Every batch target is authorized before any remote mutation. A managed-looking name is not
	// evidence of ownership: a source branch may literally be named `sofa/work/run-1/example`, so
	// the configured Ledger decides whether this adapter may write each target ref.
	if a.Ledger != nil {
		for _, pair := range pairs {
			if err := a.Ledger.EnsureWritable(cleanURL, pair.branch); err != nil {
				return err
			}
		}
	}

	env, secrets, cleanup, err := a.buildAuthEnvCtx(ctx, cleanURL, auth)
	if err != nil {
		return err
	}
	defer cleanup()

	targets := make([]string, 0, len(pairs))
	for _, pair := range pairs {
		targets = append(targets, pair.branch)
	}
	tips, err := a.lsRemoteBranchTips(ctx, cleanURL, targets, env, secrets)
	if err != nil {
		return err
	}
	pending, err := selectPendingAnchors(pairs, tips)
	if err != nil {
		return err
	}
	if len(pending) == 0 {
		return nil
	}

	dir, err := os.MkdirTemp("", "sofa-anchor-*")
	if err != nil {
		return fmt.Errorf("create anchor repository: %w", err)
	}
	defer func() { _ = os.RemoveAll(dir) }()
	if err := a.initIsolatedBareRepo(ctx, dir, objectFormatForSHA(uniqueSHAs[0]), env, secrets); err != nil {
		return err
	}

	fetchArgs := make([]string, 0, len(uniqueSHAs)+3)
	fetchArgs = append(fetchArgs, "fetch", "--depth=1", cleanURL)
	fetchArgs = append(fetchArgs, uniqueSHAs...)
	if _, _, _, err := a.runRemoteGit(ctx, dir, env, secrets, fetchArgs...); err != nil {
		return err
	}

	// `git fetch --depth=1` records the anchored commits as shallow boundaries, and receive-pack
	// rejects any push whose tip is a shallow boundary ("shallow update not allowed") unless the
	// remote opts in. The ancestry of an anchored commit always lives on the remote already (only
	// its refs were deleted), so dropping the marker lets the single-refspec push reuse that
	// ancestry instead of re-transferring it.
	if err := os.Remove(filepath.Join(dir, "shallow")); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("clear anchor shallow boundary: %w", err)
	}

	return pushAnchorRefs(ctx, a, dir, cleanURL, pending, env, secrets)
}

type branchAnchorPair struct {
	sha       string
	branch    string
	expectOld string
}

func planBranchAnchors(specs []BranchAnchorSpec) ([]string, []branchAnchorPair, error) {
	uniqueSHAs := make([]string, 0, len(specs))
	seenSHAs := make(map[string]struct{}, len(specs))
	pairs := make([]branchAnchorPair, 0, len(specs))
	seenPairs := make(map[string]struct{}, len(specs))
	pairSHA := make(map[string]string, len(specs))
	for _, spec := range specs {
		sha := strings.TrimSpace(spec.CommitSHA)
		if !IsValidCommitSHA(sha) {
			return nil, nil, fmt.Errorf("%w: commit_sha %q", ErrInvalidBaseSHA, spec.CommitSHA)
		}
		expectOld := strings.TrimSpace(spec.ExpectedOldSHA)
		if expectOld != "" && !IsValidCommitSHA(expectOld) {
			return nil, nil, fmt.Errorf("%w: expected_old_sha %q", ErrInvalidBaseSHA, spec.ExpectedOldSHA)
		}
		cleanBranch, err := validateBranchForCLI(spec.TargetBranch)
		if err != nil {
			return nil, nil, err
		}
		if !isManagedAnchorBranch(cleanBranch) {
			return nil, nil, fmt.Errorf("anchor target %q must be a managed sofa branch (%s)",
				cleanBranch, strings.Join(managedAnchorBranchPrefixes, ", "))
		}
		if _, ok := seenSHAs[sha]; !ok {
			seenSHAs[sha] = struct{}{}
			uniqueSHAs = append(uniqueSHAs, sha)
		}
		// One refspec per branch: two commits racing for the same target ref is a caller bug, and
		// letting it through would make the push outcome depend on refspec ordering.
		if prev, ok := pairSHA[cleanBranch]; ok && prev != sha {
			return nil, nil, fmt.Errorf("anchor target %q was requested for two different commits (%s, %s)",
				cleanBranch, prev, sha)
		}
		pairKey := sha + "\x00" + cleanBranch
		if _, ok := seenPairs[pairKey]; ok {
			continue
		}
		seenPairs[pairKey] = struct{}{}
		pairSHA[cleanBranch] = sha
		pairs = append(pairs, branchAnchorPair{sha: sha, branch: cleanBranch, expectOld: expectOld})
	}
	return uniqueSHAs, pairs, nil
}

// selectPendingAnchors reconciles each requested anchor with the current remote tip.
func selectPendingAnchors(pairs []branchAnchorPair, tips map[string]string) ([]branchAnchorPair, error) {
	pending := make([]branchAnchorPair, 0, len(pairs))
	for _, pair := range pairs {
		tip := tips[pair.branch]
		switch {
		case tip == "":
			pending = append(pending, pair)
		case tip == pair.sha:
			// The ref already serves exactly the requested commit, so a replay is a no-op.
		case pair.expectOld == "":
			return nil, fmt.Errorf("anchor target %q already exists at %s: an existing anchor tip must not be advanced without an authorised re-pin lease", pair.branch, tip)
		case !strings.EqualFold(pair.expectOld, tip):
			return nil, fmt.Errorf("anchor target %q moved to %s while the lease expected %s: refusing a stale re-pin", pair.branch, tip, pair.expectOld)
		default:
			pending = append(pending, pair)
		}
	}
	return pending, nil
}

func pushAnchorRefs(
	ctx context.Context,
	a *CLIAdapter,
	dir, cleanURL string,
	pending []branchAnchorPair,
	env, secrets []string,
) error {
	pushArgs := make([]string, 0, len(pending)+2)
	pushArgs = append(pushArgs, "push")
	// Every refspec carries a lease: an absent target is published create-only (an empty lease tip
	// means "this ref must not exist"), and a ledger-authorised re-pin may move the ref to a commit
	// that is not a descendant of the current tip, which a plain push rejects. Leasing against the
	// tip the ledger authorised the move from keeps a concurrent advance of the same ref safe.
	for _, pair := range pending {
		pushArgs = append(pushArgs, fmt.Sprintf("--force-with-lease=%s:%s",
			fullBranchRef(pair.branch), pair.expectOld))
	}
	pushArgs = append(pushArgs, cleanURL)
	for _, pair := range pending {
		pushArgs = append(pushArgs, pair.sha+":"+fullBranchRef(pair.branch))
	}
	_, _, _, err := a.runRemoteGit(ctx, dir, env, secrets, pushArgs...)
	return err
}

// lsRemoteBranchTips resolves the current remote tip of every named branch in a single
// `git ls-remote` probe. Absent branches are simply missing from the returned map.
func (a *CLIAdapter) lsRemoteBranchTips(ctx context.Context, cleanURL string, branches []string, env []string, secrets []string) (map[string]string, error) {
	tips := make(map[string]string, len(branches))
	if len(branches) == 0 {
		return tips, nil
	}
	args := make([]string, 0, len(branches)+2)
	args = append(args, "ls-remote", cleanURL)
	wanted := make(map[string]string, len(branches))
	for _, branch := range branches {
		fullRef := fullBranchRef(branch)
		if _, ok := wanted[fullRef]; ok {
			continue
		}
		wanted[fullRef] = branch
		args = append(args, fullRef)
	}
	stdout, _, _, err := a.runRemoteGit(ctx, "", env, secrets, args...)
	if err != nil {
		return nil, err
	}
	for _, line := range strings.Split(stdout, "\n") {
		fields := strings.Fields(strings.TrimSpace(line))
		if len(fields) < 2 {
			continue
		}
		branch, ok := wanted[fields[1]]
		if !ok || !IsValidCommitSHA(fields[0]) {
			continue
		}
		tips[branch] = strings.ToLower(fields[0])
	}
	return tips, nil
}

// BranchContainsSHA reports whether remoteBranch exists on repoURL, its tip headSHA, and whether
// targetSHA equals or is an ancestor of headSHA. Missing remote branches return ("", false, nil).
func (a *CLIAdapter) BranchContainsSHA(ctx context.Context, repoURL, remoteBranch, targetSHA string, auth AuthConfig) (string, bool, error) {
	cleanURL, err := validateRepoURLForCLI(repoURL)
	if err != nil {
		return "", false, err
	}
	cleanBranch, err := validateBranchForCLI(remoteBranch)
	if err != nil {
		return "", false, err
	}
	if !IsValidCommitSHA(targetSHA) {
		return "", false, fmt.Errorf("%w: %q", ErrInvalidBaseSHA, targetSHA)
	}

	env, secrets, cleanup, err := a.buildAuthEnvCtx(ctx, cleanURL, auth)
	if err != nil {
		return "", false, err
	}
	defer cleanup()

	headSHA, err := a.lsRemoteBranchSHA(ctx, cleanURL, cleanBranch, env, secrets)
	if err != nil {
		return "", false, err
	}
	if headSHA == "" {
		return "", false, nil
	}
	if headSHA == targetSHA {
		return headSHA, true, nil
	}

	tmpDir, err := os.MkdirTemp("", "sofa-git-contains-*")
	if err != nil {
		return "", false, fmt.Errorf("create temp verification repo: %w", err)
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	if err := a.initIsolatedRepo(ctx, tmpDir, objectFormatForSHA(targetSHA), env, secrets); err != nil {
		return "", false, err
	}

	refspec := "+" + fullBranchRef(cleanBranch) + ":refs/remotes/sofa/check"
	if _, _, _, err := a.runRemoteGit(ctx, tmpDir, env, secrets, "fetch", "--no-tags", cleanURL, refspec); err != nil {
		return "", false, err
	}
	fetchedHeadOut, _, _, err := a.runGit(ctx, tmpDir, env, secrets, "rev-parse", "refs/remotes/sofa/check")
	if err != nil {
		return "", false, err
	}
	fetchedHead := strings.TrimSpace(fetchedHeadOut)
	if fetchedHead == targetSHA {
		return fetchedHead, true, nil
	}

	objType, _, catCode, catErr := a.runGit(ctx, tmpDir, env, secrets, "cat-file", "-t", targetSHA)
	if catErr != nil || catCode != 0 || strings.TrimSpace(objType) != "commit" {
		if ctx != nil && ctx.Err() != nil {
			return "", false, ctx.Err()
		}
		return fetchedHead, false, nil
	}

	_, _, ancCode, ancErr := a.runGit(ctx, tmpDir, env, secrets, "merge-base", "--is-ancestor", targetSHA, "refs/remotes/sofa/check")
	switch ancCode {
	case 0:
		return fetchedHead, true, nil
	case 1:
		return fetchedHead, false, nil
	default:
		return "", false, ancErr
	}
}

// SquashCommitsSinceBase creates a single deterministic commit on top of baseSHA whose tree is
// byte-for-byte identical to headSHA's tree, without mutating workspaceDir's working tree, index,
// or checked-out HEAD.
//
// It validates both SHAs, requires baseSHA to be an ancestor of headSHA, and short-circuits with
// (baseSHA, false, nil) when the net tree change is empty. Otherwise it pins the author/committer
// identity and dates from headSHA before running git commit-tree, so replaying the same
// (baseSHA, headSHA, message) triple always yields the same commit SHA.
func (a *CLIAdapter) SquashCommitsSinceBase(
	ctx context.Context,
	workspaceDir, baseSHA, headSHA, message string,
) (string, bool, error) {
	if strings.TrimSpace(workspaceDir) == "" {
		return "", false, errors.New("workspace directory is required")
	}
	if !IsValidCommitSHA(baseSHA) {
		return "", false, fmt.Errorf("%w: base_sha %q", ErrInvalidBaseSHA, baseSHA)
	}
	if !IsValidCommitSHA(headSHA) {
		return "", false, fmt.Errorf("%w: commit_sha %q", ErrInvalidBaseSHA, headSHA)
	}
	env, secrets, cleanup, err := a.buildAuthEnvCtx(ctx, "", AuthConfig{})
	if err != nil {
		return "", false, err
	}
	defer cleanup()

	if _, _, _, err := a.runGit(ctx, workspaceDir, env, secrets, "merge-base", "--is-ancestor", baseSHA, headSHA); err != nil {
		return "", false, fmt.Errorf("squash base %s is not an ancestor of %s: %w", baseSHA, headSHA, err)
	}

	treeSHA, err := a.commitTreeSHA(ctx, workspaceDir, env, secrets, headSHA)
	if err != nil {
		return "", false, err
	}
	baseTreeSHA, err := a.commitTreeSHA(ctx, workspaceDir, env, secrets, baseSHA)
	if err != nil {
		return "", false, err
	}
	if headSHA == baseSHA || treeSHA == baseTreeSHA {
		return baseSHA, false, nil
	}
	if strings.TrimSpace(message) == "" {
		return "", false, errors.New("squash commit message must not be empty")
	}

	commitEnv, err := a.deterministicCommitEnv(ctx, workspaceDir, env, secrets, headSHA)
	if err != nil {
		return "", false, err
	}

	out, _, _, err := a.runGit(ctx, workspaceDir, commitEnv, secrets, "commit-tree", treeSHA, "-p", baseSHA, "-m", message)
	if err != nil {
		return "", false, err
	}
	squashedSHA := strings.TrimSpace(out)
	if !IsValidCommitSHA(squashedSHA) {
		return "", false, fmt.Errorf("unexpected squashed sha %q", squashedSHA)
	}
	return squashedSHA, true, nil
}

// CommitTreeSHA returns the Git tree object SHA recorded by commitSHA in workspaceDir.
func (a *CLIAdapter) CommitTreeSHA(ctx context.Context, workspaceDir, commitSHA string) (string, error) {
	if strings.TrimSpace(workspaceDir) == "" {
		return "", errors.New("workspace directory is required")
	}
	cleanSHA := strings.TrimSpace(commitSHA)
	if !IsValidCommitSHA(cleanSHA) {
		return "", fmt.Errorf("unexpected commit sha %q", cleanSHA)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return a.commitTreeSHA(ctx, workspaceDir, nil, nil, cleanSHA)
}

// WorktreeTreeSHA returns the Git tree object SHA of workspaceDir's current worktree content.
// It mirrors stageAllPreservingExecutableModes in a throwaway index (GIT_INDEX_FILE) so the real
// index is never mutated, and preserves executable bits recorded in the real index the same way a
// checkpoint commit does.
func (a *CLIAdapter) WorktreeTreeSHA(ctx context.Context, workspaceDir string) (string, error) {
	return a.worktreeTreeSHA(ctx, workspaceDir, nil)
}

// WorktreeTreeSHAExcluding mirrors a checkpoint commit that omits ephemeral_writable_paths.
func (a *CLIAdapter) WorktreeTreeSHAExcluding(ctx context.Context, workspaceDir string, ephemeralGlobs []string) (string, error) {
	safeGlobs, err := validateSafeEphemeralGlobs(ephemeralGlobs)
	if err != nil {
		return "", err
	}
	return a.worktreeTreeSHA(ctx, workspaceDir, safeGlobs)
}

func (a *CLIAdapter) worktreeTreeSHA(ctx context.Context, workspaceDir string, ephemeralGlobs []string) (string, error) {
	if strings.TrimSpace(workspaceDir) == "" {
		return "", errors.New("workspace directory is required")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := a.validateWorkspaceLimits(ctx, workspaceDir, ephemeralGlobs); err != nil {
		return "", err
	}
	executable, err := a.indexExecutablePaths(ctx, workspaceDir, nil, nil)
	if err != nil {
		return "", err
	}
	tmpDir, err := os.MkdirTemp("", "sofa-treehash-")
	if err != nil {
		return "", fmt.Errorf("worktree tree hash: create temp index dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()
	indexPath := filepath.Join(tmpDir, "index")
	env := append(sanitizedGitBaseEnv(os.Environ()), "GIT_TERMINAL_PROMPT=0", "GIT_INDEX_FILE="+indexPath)
	if _, _, _, err := a.runGit(ctx, workspaceDir, env, nil, "read-tree", "HEAD"); err != nil {
		return "", fmt.Errorf("worktree tree hash: read HEAD: %w", err)
	}
	if len(ephemeralGlobs) == 0 {
		if _, _, _, err := a.runGit(ctx, workspaceDir, env, nil, "add", "-A"); err != nil {
			return "", fmt.Errorf("worktree tree hash: stage worktree: %w", err)
		}
	} else {
		changed, err := a.StatusPaths(ctx, workspaceDir)
		if err != nil {
			return "", fmt.Errorf("worktree tree hash: status workspace: %w", err)
		}
		stageSet := make(map[string]struct{}, len(changed))
		addStagePath := func(raw string) {
			cleaned := cleanRelPOSIXPath(raw)
			if cleaned == "" || matchesAnyGlob(cleaned, ephemeralGlobs) {
				return
			}
			stageSet[cleaned] = struct{}{}
		}
		for _, entry := range changed {
			addStagePath(entry.Path)
			addStagePath(entry.OldPath)
		}
		if stagePaths := sortedPathSet(stageSet); len(stagePaths) > 0 {
			args := append([]string{"add", "-A", "--"}, stagePaths...)
			if _, _, _, err := a.runGit(ctx, workspaceDir, env, nil, args...); err != nil {
				return "", fmt.Errorf("worktree tree hash: stage persistent worktree: %w", err)
			}
		}
	}
	if len(executable) > 0 {
		cached, err := a.indexCachedPaths(ctx, workspaceDir, env, nil)
		if err != nil {
			return "", err
		}
		existing := make([]string, 0, len(executable))
		for _, rel := range executable {
			if len(ephemeralGlobs) > 0 && matchesAnyGlob(cleanRelPOSIXPath(rel), ephemeralGlobs) {
				continue
			}
			if _, ok := cached[rel]; ok {
				existing = append(existing, rel)
			}
		}
		if len(existing) > 0 {
			args := append([]string{"update-index", "--chmod=+x", "--"}, existing...)
			if _, _, _, err := a.runGit(ctx, workspaceDir, env, nil, args...); err != nil {
				return "", fmt.Errorf("worktree tree hash: preserve executable modes: %w", err)
			}
		}
	}
	out, _, _, err := a.runGit(ctx, workspaceDir, env, nil, "write-tree")
	if err != nil {
		return "", fmt.Errorf("worktree tree hash: write tree: %w", err)
	}
	treeSHA := strings.TrimSpace(out)
	if !IsValidCommitSHA(treeSHA) {
		return "", fmt.Errorf("unexpected tree sha %q", treeSHA)
	}
	return treeSHA, nil
}

func (a *CLIAdapter) commitTreeSHA(ctx context.Context, workDir string, env, secrets []string, sha string) (string, error) {
	out, _, _, err := a.runGit(ctx, workDir, env, secrets, "rev-parse", sha+"^{tree}")
	if err != nil {
		return "", err
	}
	treeSHA := strings.TrimSpace(out)
	if !IsValidCommitSHA(treeSHA) {
		return "", fmt.Errorf("unexpected tree sha %q for commit %s", treeSHA, sha)
	}
	return treeSHA, nil
}

func (a *CLIAdapter) commitTimestamp(ctx context.Context, workDir string, env, secrets []string, sha, format string) (string, error) {
	out, _, _, err := a.runGit(ctx, workDir, env, secrets, "show", "-s", "--format="+format, sha)
	if err != nil {
		return "", err
	}
	unix := strings.TrimSpace(out)
	if unix == "" {
		return "", fmt.Errorf("commit %s has no %s timestamp", sha, format)
	}
	return unix, nil
}

// DeleteRemoteBranch idempotently deletes remoteBranch from repoURL.
// When Ledger is configured, remoteBranch must already be registered.
func (a *CLIAdapter) DeleteRemoteBranch(ctx context.Context, repoURL, remoteBranch string, auth AuthConfig) error {
	_, err := a.DeleteRemoteBranches(ctx, repoURL, []string{remoteBranch}, auth)
	return err
}

// RebaseCandidate fetches targetBranch and candidateBranch into workDir, rebases candidate onto
// targetBranch's tip, and either aborts returning conflict details or leaves workDir at RebasedSHA.
//
// It is the backwards-compatible entry point for the default "rebase" strategy; callers that need
// merge or squash semantics use IntegrateCandidate.
func (a *CLIAdapter) RebaseCandidate(ctx context.Context, repoURL, targetBranch, candidateBranch, workDir string, auth AuthConfig) (RebaseOutcome, error) {
	return a.IntegrateCandidate(ctx, repoURL, targetBranch, candidateBranch, "", StrategyRebase, workDir, auth)
}

// IntegrateCandidate fetches targetBranch and candidateBranch into workDir and integrates the
// candidate with the requested strategy, either returning a clean integrated HEAD (RebasedSHA) or
// rolling the worktree back and reporting the conflicting files.
//
// When candidateCommitSHA is non-empty it is the control-plane-approved / publication-confirmed
// commit of the candidate. The fetched ref is resolved once and MUST match it; every strategy then
// integrates that fetched commit, so a concurrent candidate advance can never substitute a
// different tree between the verification and the integration.
func (a *CLIAdapter) IntegrateCandidate(ctx context.Context, repoURL, targetBranch, candidateBranch, candidateCommitSHA string, strategy MergeStrategy, workDir string, auth AuthConfig) (RebaseOutcome, error) {
	return a.integrateCandidate(ctx, repoURL, targetBranch, candidateBranch, candidateCommitSHA, strategy, workDir, auth)
}

// IntegrateCandidateAt verifies the fetched candidate SHA equals expectedCandidateSHA and then
// integrates that same fetched commit object. A mismatch aborts before any rebase/merge/squash.
func (a *CLIAdapter) IntegrateCandidateAt(ctx context.Context, repoURL, targetBranch, candidateBranch, expectedCandidateSHA string, strategy MergeStrategy, workDir string, auth AuthConfig) (RebaseOutcome, error) {
	return a.integrateCandidate(ctx, repoURL, targetBranch, candidateBranch, expectedCandidateSHA, strategy, workDir, auth)
}

var _ ExpectedVersionIntegrator = (*CLIAdapter)(nil)

func (a *CLIAdapter) integrateCandidate(ctx context.Context, repoURL, targetBranch, candidateBranch, candidateCommitSHA string, strategy MergeStrategy, workDir string, auth AuthConfig) (RebaseOutcome, error) {
	cleanURL, err := validateRepoURLForCLI(repoURL)
	if err != nil {
		return RebaseOutcome{}, err
	}
	cleanTarget, err := validateBranchForCLI(targetBranch)
	if err != nil {
		return RebaseOutcome{}, err
	}
	cleanCandidate, err := validateBranchForCLI(candidateBranch)
	if err != nil {
		return RebaseOutcome{}, err
	}
	if strings.TrimSpace(workDir) == "" {
		return RebaseOutcome{}, errors.New("integration work directory is required")
	}
	normalized := NormalizeMergeStrategy(string(strategy))
	switch normalized {
	case StrategyRebase, StrategyMerge, StrategySquash:
	default:
		return RebaseOutcome{}, fmt.Errorf("unsupported merge strategy %q", strategy)
	}

	env, secrets, cleanup, err := a.buildAuthEnvCtx(ctx, cleanURL, auth)
	if err != nil {
		return RebaseOutcome{}, err
	}
	defer cleanup()

	objectFormat := objectFormatForSHA(candidateCommitSHA)
	if objectFormat == "" && strings.TrimSpace(candidateCommitSHA) == "" {
		if probedSHA, probeErr := a.lsRemoteBranchSHA(ctx, cleanURL, cleanTarget, env, secrets); probeErr == nil && probedSHA != "" {
			objectFormat = objectFormatForSHA(probedSHA)
		}
	}
	if err := a.initIsolatedRepo(ctx, workDir, objectFormat, env, secrets); err != nil {
		return RebaseOutcome{}, err
	}

	targetSHA, err := a.fetchIsolatedRef(ctx, workDir, cleanURL, cleanTarget, "refs/remotes/sofa/target", env, secrets)
	if err != nil {
		return RebaseOutcome{}, err
	}
	candidateSHA, err := a.fetchIsolatedRef(ctx, workDir, cleanURL, cleanCandidate, "refs/remotes/sofa/candidate", env, secrets)
	if err != nil {
		return RebaseOutcome{}, err
	}
	if err := verifyCandidateSHA(candidateSHA, candidateCommitSHA); err != nil {
		return RebaseOutcome{}, err
	}

	switch normalized {
	case StrategyMerge:
		return a.integrateMerge(ctx, workDir, targetSHA, candidateSHA, cleanTarget, cleanCandidate, env, secrets)
	case StrategySquash:
		return a.integrateSquash(ctx, workDir, targetSHA, candidateSHA, cleanTarget, cleanCandidate, env, secrets)
	default:
		return a.integrateRebase(ctx, workDir, targetSHA, candidateSHA, env, secrets)
	}
}

// verifyCandidateSHA rejects a fetched candidate that differs from the commit the control plane
// approved. An empty approved SHA keeps the backwards-compatible unverified path.
func verifyCandidateSHA(fetchedSHA, approvedSHA string) error {
	approvedSHA = strings.TrimSpace(approvedSHA)
	if approvedSHA == "" {
		return nil
	}
	if !IsValidCommitSHA(approvedSHA) {
		return fmt.Errorf("%w: candidate_commit_sha %q", ErrInvalidBaseSHA, approvedSHA)
	}
	if !strings.EqualFold(fetchedSHA, approvedSHA) {
		return &CandidateVersionMismatchError{Expected: approvedSHA, Actual: fetchedSHA}
	}
	return nil
}

func (a *CLIAdapter) fetchIsolatedRef(ctx context.Context, workDir, repoURL, branch, destRef string, env, secrets []string) (string, error) {
	refspec := "+" + fullBranchRef(branch) + ":" + destRef
	if _, _, _, err := a.runRemoteGit(ctx, workDir, env, secrets, "fetch", "--no-tags", repoURL, refspec); err != nil {
		return "", err
	}
	out, _, _, err := a.runGit(ctx, workDir, env, secrets, "rev-parse", destRef)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(out), nil
}

func (a *CLIAdapter) integrateRebase(ctx context.Context, workDir, targetSHA, candidateSHA string, env, secrets []string) (RebaseOutcome, error) {
	if _, _, _, err := a.runGit(ctx, workDir, env, secrets, "checkout", "-B", "candidate", candidateSHA); err != nil {
		return RebaseOutcome{}, err
	}

	rebaseStdout, rebaseStderr, _, rebaseErr := a.runGit(ctx, workDir, env, secrets, "rebase", targetSHA)
	if rebaseErr == nil {
		headOut, _, _, err := a.runGit(ctx, workDir, env, secrets, "rev-parse", "HEAD")
		if err != nil {
			return RebaseOutcome{}, err
		}
		return RebaseOutcome{
			Conflicted: false,
			TargetSHA:  targetSHA,
			RebasedSHA: strings.TrimSpace(headOut),
		}, nil
	}

	conflictFiles, collectErr := a.collectUnmergedPaths(ctx, workDir, env, secrets)
	if collectErr != nil {
		return RebaseOutcome{}, fmt.Errorf("collect rebase conflict files: %w (original: %w)", collectErr, rebaseErr)
	}
	// Unmerged index paths are the only proof of a real conflict. An in-progress rebase with a
	// clean index means the replay failed for a non-conflict reason, so the workspace is cleaned
	// up but the original Git error is propagated instead of being misreported as source rework.
	if len(conflictFiles) == 0 {
		if !isRebaseInProgress(workDir) {
			return RebaseOutcome{}, rebaseErr
		}
		if _, _, _, abortErr := a.runGit(ctx, workDir, env, secrets, "rebase", "--abort"); abortErr != nil {
			return RebaseOutcome{}, fmt.Errorf("rebase cleanup failed: %w (original: %w)", abortErr, rebaseErr)
		}
		if err := a.assertCleanWorktree(ctx, workDir, env, secrets); err != nil {
			return RebaseOutcome{}, err
		}
		return RebaseOutcome{}, rebaseErr
	}
	if _, _, _, abortErr := a.runGit(ctx, workDir, env, secrets, "rebase", "--abort"); abortErr != nil {
		return RebaseOutcome{}, fmt.Errorf("rebase conflict abort failed: %w (original: %w)", abortErr, rebaseErr)
	}
	if err := a.assertCleanWorktree(ctx, workDir, env, secrets); err != nil {
		return RebaseOutcome{}, err
	}
	return RebaseOutcome{
		Conflicted:    true,
		TargetSHA:     targetSHA,
		ConflictFiles: conflictFiles,
		Details:       integrationConflictDetails(rebaseStderr, rebaseStdout, rebaseErr),
	}, nil
}

func (a *CLIAdapter) integrateMerge(ctx context.Context, workDir, targetSHA, candidateSHA, targetBranch, candidateBranch string, env, secrets []string) (RebaseOutcome, error) {
	if _, _, _, err := a.runGit(ctx, workDir, env, secrets, "checkout", "-B", "sofa-target", targetSHA); err != nil {
		return RebaseOutcome{}, err
	}

	mergeStdout, mergeStderr, _, mergeErr := a.runGit(ctx, workDir, env, secrets, "merge", "--no-ff", "--no-edit", candidateSHA)
	if mergeErr != nil {
		conflictFiles, collectErr := a.collectUnmergedPaths(ctx, workDir, env, secrets)
		if collectErr != nil {
			return RebaseOutcome{}, fmt.Errorf("collect merge conflict files: %w (original: %w)", collectErr, mergeErr)
		}
		// MERGE_HEAD only proves a merge is in progress; it does not prove the index has unmerged
		// entries. A clean-index failure (commit hook, identity, IO) must surface as an error, not
		// as source rework with an empty ConflictFiles list.
		if len(conflictFiles) == 0 {
			if isMergeInProgress(workDir) {
				if _, _, _, abortErr := a.runGit(ctx, workDir, env, secrets, "merge", "--abort"); abortErr != nil {
					return RebaseOutcome{}, fmt.Errorf("merge cleanup failed: %w (original: %w)", abortErr, mergeErr)
				}
				if err := a.assertCleanWorktree(ctx, workDir, env, secrets); err != nil {
					return RebaseOutcome{}, err
				}
			}
			return RebaseOutcome{}, mergeErr
		}
		if _, _, _, abortErr := a.runGit(ctx, workDir, env, secrets, "merge", "--abort"); abortErr != nil {
			return RebaseOutcome{}, fmt.Errorf("merge conflict abort failed: %w (original: %w)", abortErr, mergeErr)
		}
		if err := a.assertCleanWorktree(ctx, workDir, env, secrets); err != nil {
			return RebaseOutcome{}, err
		}
		return RebaseOutcome{
			Conflicted:    true,
			TargetSHA:     targetSHA,
			ConflictFiles: conflictFiles,
			Details:       integrationConflictDetails(mergeStderr, mergeStdout, mergeErr),
		}, nil
	}

	headOut, _, _, err := a.runGit(ctx, workDir, env, secrets, "rev-parse", "HEAD")
	if err != nil {
		return RebaseOutcome{}, err
	}
	integratedSHA := strings.TrimSpace(headOut)
	if integratedSHA == targetSHA {
		// Git refuses to create a `--no-ff` commit when the candidate is already contained. This is
		// the merge strategy's single documented no-op exception (symmetric with squash): report the
		// unchanged target SHA instead of silently pretending a two-parent commit was produced.
		if err := a.assertCleanWorktree(ctx, workDir, env, secrets); err != nil {
			return RebaseOutcome{}, err
		}
		return RebaseOutcome{
			Conflicted: false,
			TargetSHA:  targetSHA,
			RebasedSHA: targetSHA,
		}, nil
	}
	parentCount, countErr := a.firstCommitParentCount(ctx, workDir, env, secrets)
	if countErr != nil {
		return RebaseOutcome{}, countErr
	}
	if parentCount != 2 {
		return RebaseOutcome{}, fmt.Errorf("merge of %q onto %q produced %d parents, want 2", candidateBranch, targetBranch, parentCount)
	}
	return RebaseOutcome{
		Conflicted: false,
		TargetSHA:  targetSHA,
		RebasedSHA: integratedSHA,
	}, nil
}

func (a *CLIAdapter) integrateSquash(ctx context.Context, workDir, targetSHA, candidateSHA, targetBranch, candidateBranch string, env, secrets []string) (RebaseOutcome, error) {
	if _, _, _, err := a.runGit(ctx, workDir, env, secrets, "checkout", "-B", "sofa-target", targetSHA); err != nil {
		return RebaseOutcome{}, err
	}

	squashStdout, squashStderr, _, squashErr := a.runGit(ctx, workDir, env, secrets, "merge", "--squash", candidateSHA)
	if squashErr != nil {
		conflictFiles, collectErr := a.collectUnmergedPaths(ctx, workDir, env, secrets)
		if collectErr != nil {
			return RebaseOutcome{}, fmt.Errorf("collect squash conflict files: %w (original: %w)", collectErr, squashErr)
		}
		if len(conflictFiles) > 0 {
			if _, _, _, resetErr := a.runGit(ctx, workDir, env, secrets, "reset", "--merge"); resetErr != nil {
				return RebaseOutcome{}, fmt.Errorf("squash conflict reset failed: %w (original: %w)", resetErr, squashErr)
			}
			if err := a.assertCleanWorktree(ctx, workDir, env, secrets); err != nil {
				return RebaseOutcome{}, err
			}
			return RebaseOutcome{
				Conflicted:    true,
				TargetSHA:     targetSHA,
				ConflictFiles: conflictFiles,
				Details:       integrationConflictDetails(squashStderr, squashStdout, squashErr),
			}, nil
		}
		return RebaseOutcome{}, squashErr
	}

	// An empty staged diff means the candidate is already contained: never create an empty commit.
	_, _, diffCode, diffErr := a.runGit(ctx, workDir, env, secrets, "-c", "core.quotepath=false", "diff", "--cached", "--quiet")
	if diffErr != nil && diffCode != 1 {
		return RebaseOutcome{}, diffErr
	}
	if diffErr == nil {
		return RebaseOutcome{Conflicted: false, TargetSHA: targetSHA, RebasedSHA: targetSHA}, nil
	}

	commitEnv, err := a.deterministicCommitEnv(ctx, workDir, env, secrets, candidateSHA)
	if err != nil {
		return RebaseOutcome{}, err
	}
	if _, _, _, err := a.runGit(ctx, workDir, commitEnv, secrets, "commit", "--no-verify", "-m", squashCommitMessage(candidateBranch, candidateSHA, targetBranch)); err != nil {
		return RebaseOutcome{}, err
	}
	headOut, _, _, err := a.runGit(ctx, workDir, env, secrets, "rev-parse", "HEAD")
	if err != nil {
		return RebaseOutcome{}, err
	}
	return RebaseOutcome{
		Conflicted: false,
		TargetSHA:  targetSHA,
		RebasedSHA: strings.TrimSpace(headOut),
	}, nil
}

// deterministicCommitEnv pins the author/committer identity and dates used by every deterministic
// sofa commit, deriving both dates from commitSHA so replaying the same input yields the same commit
// SHA. It is shared by SquashCommitsSinceBase and the squash integration strategy so the two commit
// workflows can never drift apart on identity or timestamp rendering.
func (a *CLIAdapter) deterministicCommitEnv(ctx context.Context, workDir string, env, secrets []string, commitSHA string) ([]string, error) {
	authorUnix, err := a.commitTimestamp(ctx, workDir, env, secrets, commitSHA, "%at")
	if err != nil {
		return nil, err
	}
	committerUnix, err := a.commitTimestamp(ctx, workDir, env, secrets, commitSHA, "%ct")
	if err != nil {
		return nil, err
	}
	return append(append([]string(nil), env...),
		"GIT_AUTHOR_NAME=sofa-worker",
		"GIT_AUTHOR_EMAIL=sofa-worker@sofa.local",
		"GIT_COMMITTER_NAME=sofa-worker",
		"GIT_COMMITTER_EMAIL=sofa-worker@sofa.local",
		"GIT_AUTHOR_DATE="+authorUnix+" +0000",
		"GIT_COMMITTER_DATE="+committerUnix+" +0000",
	), nil
}

func squashCommitMessage(candidateBranch, candidateSHA, targetBranch string) string {
	return fmt.Sprintf("sofa: squash %s (%s) onto %s", candidateBranch, candidateSHA, targetBranch)
}

func integrationConflictDetails(stderr, stdout string, gitErr error) string {
	return strings.TrimSpace(strings.Join(nonEmptyStrings(stderr, stdout, gitErr.Error()), "\n"))
}

// collectUnmergedPaths lists the index paths still in an unmerged state. A non-nil error means the
// conflict set could not be determined, which callers must surface instead of assuming "no conflict".
func (a *CLIAdapter) collectUnmergedPaths(ctx context.Context, workDir string, env, secrets []string) ([]string, error) {
	out, _, _, err := a.runGit(ctx, workDir, env, secrets, "-c", "core.quotepath=false", "diff", "--name-only", "--diff-filter=U", "-z")
	if err != nil {
		return nil, err
	}
	return parseNulSeparatedPaths(out), nil
}

func (a *CLIAdapter) firstCommitParentCount(ctx context.Context, workDir string, env, secrets []string) (int, error) {
	out, _, _, err := a.runGit(ctx, workDir, env, secrets, "rev-list", "--parents", "-n", "1", "HEAD")
	if err != nil {
		return 0, err
	}
	fields := strings.Fields(strings.TrimSpace(out))
	if len(fields) == 0 {
		return 0, errors.New("rev-list returned no commit")
	}
	return len(fields) - 1, nil
}

func (a *CLIAdapter) assertCleanWorktree(ctx context.Context, workDir string, env, secrets []string) error {
	out, _, _, err := a.runGit(ctx, workDir, env, secrets, "status", "--porcelain")
	if err != nil {
		return err
	}
	if dirty := strings.TrimSpace(out); dirty != "" {
		return fmt.Errorf("worktree %q is not clean after conflict cleanup:\n%s", workDir, dirty)
	}
	return nil
}

func isMergeInProgress(workDir string) bool {
	_, err := os.Stat(filepath.Join(workDir, ".git", "MERGE_HEAD"))
	return err == nil
}

func parseNulSeparatedPaths(raw string) []string {
	if raw == "" {
		return nil
	}
	seen := make(map[string]struct{})
	var out []string
	for _, seg := range strings.Split(raw, "\x00") {
		if seg == "" {
			continue
		}
		p := filepath.ToSlash(seg)
		if _, dup := seen[p]; dup {
			continue
		}
		seen[p] = struct{}{}
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

func isRebaseInProgress(workDir string) bool {
	for _, sub := range []string{"rebase-merge", "rebase-apply"} {
		if _, err := os.Stat(filepath.Join(workDir, ".git", sub)); err == nil {
			return true
		}
	}
	return false
}

func nonEmptyStrings(items ...string) []string {
	out := make([]string, 0, len(items))
	for _, item := range items {
		if strings.TrimSpace(item) != "" {
			out = append(out, strings.TrimSpace(item))
		}
	}
	return out
}
