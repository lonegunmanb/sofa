package git

import (
	"context"
	"errors"
	"log/slog"
	"math/rand/v2"
	"os/exec"
	"strings"
	"time"
)

const (
	defaultRemoteRetryMaxAttempts    = 4
	defaultRemoteRetryInitialBackoff = time.Second
	defaultRemoteRetryMaxBackoff     = 12 * time.Second
)

// RemoteRetryOptions bounds the retry loop around remote-network Git operations.
//
// A zero value is the production default: 4 total attempts, a 1s initial exponential backoff
// capped at 12s, half-to-full random jitter, and no per-attempt timeout (the caller's context
// governs). Tests inject Sleep (and usually Jitter) so they exercise the retry state machine
// without real waiting.
type RemoteRetryOptions struct {
	// MaxAttempts is the total number of tries, including the first. Values <= 0 default to 4.
	MaxAttempts int
	// InitialBackoff is the delay before the second attempt. Values <= 0 default to 1s.
	InitialBackoff time.Duration
	// MaxBackoff caps the exponential delay before jitter. Values <= 0 default to 12s.
	MaxBackoff time.Duration
	// AttemptTimeout bounds one attempt when positive. Values <= 0 apply no per-attempt timeout;
	// the caller context governs unless WithRemoteAttemptTimeout supplies an opt-in bound.
	AttemptTimeout time.Duration
	// Sleep waits for delay while honoring ctx cancellation. Nil uses a real ctx-aware timer.
	Sleep func(ctx context.Context, delay time.Duration) error
	// Jitter maps the capped exponential delay to the actual wait. Nil uses half-to-full jitter.
	Jitter func(delay time.Duration) time.Duration
}

// RetriesRemoteGit reports that CLIAdapter remote calls already run their own transient-command
// retry loop, so a wrapping dispatcher must not restart an exhausted ordinary-transient burst.
func (a *CLIAdapter) RetriesRemoteGit() bool { return true }

// transientRemoteGitErrorPatterns is the explicit, case-insensitive allowlist of transport and
// server failures that are worth retrying. Deterministic local/CAS/auth failures deliberately do
// not appear here.
var transientRemoteGitErrorPatterns = []string{
	// SSH / transport.
	"connection closed by",
	"connection reset by peer",
	"connection refused",
	"broken pipe",
	"kex_exchange_identification",
	"ssh_exchange_identification",
	"connection timed out",
	"operation timed out",
	"could not resolve host",
	"dns lookup failed",
	"temporary failure in name resolution",
	"network is unreachable",
	"early eof",
	"waitdelay expired before i/o complete",
	"unexpected disconnect while reading sideband packet",
	"the remote end hung up unexpectedly",
	// libcurl connect failures (Git's HTTPS transport reports TCP refusals this way).
	"failed to connect to",
	"could not connect to server",
	"couldn't connect to server",
	// HTTPS / server.
	"too many requests",
	"tls handshake timeout",
	"ssl_connect",
}

// nonRetryableRemoteGitErrorPatterns are deterministic rejections that must fail immediately,
// even if the same output also contains a generic transient phrase such as "unable to access"
// (Git's HTTPS auth/permission failures are reported exactly that way).
var nonRetryableRemoteGitErrorPatterns = []string{
	"stale info",
	"non-fast-forward",
	"authentication failed",
	"repository not found",
	"http 401",
	"http 403",
	"http 404",
	"the requested url returned error: 401",
	"the requested url returned error: 403",
	"the requested url returned error: 404",
	"host key verification failed",
	"url using bad/illegal format",
}

func isRetryableHTTPStatus(code int) bool {
	return code == 408 || code == 425 || code == 429 || (code >= 500 && code <= 599)
}

func scanHTTPStatusAfter(text, marker string) []int {
	var codes []int
	for offset := 0; offset < len(text); {
		idx := strings.Index(text[offset:], marker)
		if idx < 0 {
			break
		}
		pos := offset + idx + len(marker)
		for pos < len(text) && (text[pos] == ' ' || text[pos] == '\t' || text[pos] == ':' || text[pos] == '=') {
			pos++
		}
		if pos+3 <= len(text) && text[pos] >= '4' && text[pos] <= '5' &&
			text[pos+1] >= '0' && text[pos+1] <= '9' && text[pos+2] >= '0' && text[pos+2] <= '9' &&
			(pos+3 == len(text) || text[pos+3] < '0' || text[pos+3] > '9') {
			code := int(text[pos]-'0')*100 + int(text[pos+1]-'0')*10 + int(text[pos+2]-'0')
			codes = append(codes, code)
		}
		offset = pos
	}
	return codes
}

func explicitHTTPStatusCodes(text string) []int {
	var codes []int
	for _, marker := range []string{"http", "returned error:", "status code:", "status:"} {
		codes = append(codes, scanHTTPStatusAfter(text, marker)...)
	}
	return codes
}

// stripQuotedDiagnostic removes quoted URLs and identifiers (for example a repository path named
// "non-fast-forward-demo.git") so rejection markers are matched only in Git's own diagnostic
// fields, never inside a quoted remote location.
func stripQuotedDiagnostic(text string) string {
	var b strings.Builder
	b.Grow(len(text))
	var quote byte
	for i := 0; i < len(text); i++ {
		c := text[i]
		if quote != 0 {
			if c == quote {
				quote = 0
				b.WriteByte(' ')
			}
			continue
		}
		if c == '\'' || c == '"' {
			quote = c
			continue
		}
		b.WriteByte(c)
	}
	return b.String()
}

func hasAnyPattern(text string, patterns []string) bool {
	for _, pattern := range patterns {
		if strings.Contains(text, pattern) {
			return true
		}
	}
	return false
}

func hasNonRetryableRemoteGitDiagnostic(text string) bool {
	return hasAnyPattern(text, nonRetryableRemoteGitErrorPatterns) || hasPermissionDeniedRejection(text)
}

// hasPermissionDeniedRejection reports whether text contains an explicit auth or permission
// rejection. Nonfatal local warnings such as OpenSSH's failed ~/.ssh directory creation are not
// rejections, so a concurrent transport failure remains eligible for retry.
func hasPermissionDeniedRejection(text string) bool {
	for _, line := range strings.Split(text, "\n") {
		if isPermissionDeniedRejectionLine(line) {
			return true
		}
	}
	return false
}

func isPermissionDeniedRejectionLine(line string) bool {
	line = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(strings.ToLower(line)), "."))
	if line == "" {
		return false
	}
	if strings.Contains(line, "permission denied (") {
		return true
	}
	line = trimRemoteDiagnosticPrefix(line)
	if strings.HasPrefix(line, "permission denied") {
		return true
	}
	return isBareParenthesizedPermissionDenied(line)
}

func trimRemoteDiagnosticPrefix(line string) string {
	for {
		trimmed := false
		for _, prefix := range []string{"fatal: ", "error: ", "remote: ", "ssh: "} {
			if strings.HasPrefix(line, prefix) {
				line = strings.TrimSpace(strings.TrimPrefix(line, prefix))
				trimmed = true
			}
		}
		if strings.HasPrefix(line, "git ") {
			if idx := strings.Index(line, ": "); idx > len("git ") && !strings.ContainsAny(line[len("git "):idx], " \t") {
				line = strings.TrimSpace(line[idx+2:])
				trimmed = true
			}
		}
		if !trimmed {
			return line
		}
	}
}

func isBareParenthesizedPermissionDenied(line string) bool {
	const marker = "(permission denied)"
	line = strings.ReplaceAll(line, "(permission denied.)", marker)
	for offset := 0; offset < len(line); {
		idx := strings.Index(line[offset:], marker)
		if idx < 0 {
			return false
		}
		prefix := strings.TrimSpace(line[:offset+idx])
		if prefix == "" || isExecutionStatusPrefix(prefix) {
			return true
		}
		offset += idx + len(marker)
	}
	return false
}

func isExecutionStatusPrefix(prefix string) bool {
	if strings.HasPrefix(prefix, "exit status ") {
		code := strings.TrimPrefix(prefix, "exit status ")
		if code == "" {
			return false
		}
		for _, c := range code {
			if c < '0' || c > '9' {
				return false
			}
		}
		return true
	}
	if prefix == "signal: killed" || prefix == "signal: terminated" {
		return true
	}
	return prefix == "exec: waitdelay expired before i/o complete"
}

// isTransientRemoteGitError reports whether err is a retryable remote-network failure. Explicit
// HTTP status codes are classified before fallbacks, permanent rejection markers are matched
// outside quoted repository locations, and a context deadline is treated as a per-attempt timeout.
func isTransientRemoteGitError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	if errors.Is(err, context.Canceled) {
		return false
	}
	text := strings.ToLower(err.Error())
	sanitized := stripQuotedDiagnostic(text)
	if codes := explicitHTTPStatusCodes(sanitized); len(codes) > 0 {
		for _, code := range codes {
			if !isRetryableHTTPStatus(code) {
				return false
			}
		}
		return !hasNonRetryableRemoteGitDiagnostic(sanitized)
	}
	if hasNonRetryableRemoteGitDiagnostic(sanitized) {
		return false
	}
	if errors.Is(err, exec.ErrWaitDelay) {
		return true
	}
	return hasAnyPattern(sanitized, transientRemoteGitErrorPatterns)
}

// retryableRemoteGitError reports whether err may be retried while parentCtx is still live.
// Parent cancellation or deadline always stops the loop and surfaces the parent's cause.
func retryableRemoteGitError(parentCtx context.Context, err error) bool {
	if err == nil {
		return false
	}
	if parentCtx != nil && parentCtx.Err() != nil {
		return false
	}
	return isTransientRemoteGitError(err)
}

func resolveRemoteRetry(opts RemoteRetryOptions) RemoteRetryOptions {
	if opts.MaxAttempts <= 0 {
		opts.MaxAttempts = defaultRemoteRetryMaxAttempts
	}
	if opts.InitialBackoff <= 0 {
		opts.InitialBackoff = defaultRemoteRetryInitialBackoff
	}
	if opts.MaxBackoff <= 0 {
		opts.MaxBackoff = defaultRemoteRetryMaxBackoff
	}
	if opts.MaxBackoff < opts.InitialBackoff {
		opts.MaxBackoff = opts.InitialBackoff
	}
	if opts.AttemptTimeout < 0 {
		opts.AttemptTimeout = 0
	}
	if opts.Sleep == nil {
		opts.Sleep = sleepWithContext
	}
	if opts.Jitter == nil {
		opts.Jitter = defaultRemoteRetryJitter
	}
	return opts
}

func sleepWithContext(ctx context.Context, delay time.Duration) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if delay <= 0 {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
			return nil
		}
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func defaultRemoteRetryJitter(delay time.Duration) time.Duration {
	if delay <= 0 {
		return 0
	}
	half := delay / 2
	if half <= 0 {
		return delay
	}
	return half + time.Duration(rand.Int64N(int64(half)+1)) //nolint:gosec // G404: non-cryptographic retry jitter
}

func remoteRetryBackoff(opts RemoteRetryOptions, attempt int) time.Duration {
	if attempt < 1 {
		attempt = 1
	}
	delay := opts.InitialBackoff
	for i := 1; i < attempt && delay < opts.MaxBackoff; i++ {
		if delay > opts.MaxBackoff/2 {
			delay = opts.MaxBackoff
			break
		}
		delay *= 2
	}
	if delay > opts.MaxBackoff {
		delay = opts.MaxBackoff
	}
	if opts.Jitter == nil {
		return delay
	}
	return opts.Jitter(delay)
}

type remoteAttemptTimeoutKey struct{}

// WithRemoteAttemptTimeout opts ctx into a per-attempt timeout for remote Git retry loops that do
// not set an explicit RemoteRetryOptions.AttemptTimeout. A nil ctx or a non-positive timeout
// returns ctx unchanged. Callers with longer parent budgets (such as workspace checkouts) keep
// the caller context as-is unless they opt in.
func WithRemoteAttemptTimeout(ctx context.Context, timeout time.Duration) context.Context {
	if ctx == nil || timeout <= 0 {
		return ctx
	}
	return context.WithValue(ctx, remoteAttemptTimeoutKey{}, timeout)
}

func remoteAttemptTimeoutFromContext(ctx context.Context) time.Duration {
	if ctx == nil {
		return 0
	}
	timeout, _ := ctx.Value(remoteAttemptTimeoutKey{}).(time.Duration)
	if timeout <= 0 {
		return 0
	}
	return timeout
}

// RetryRemoteGit runs fn with bounded exponential backoff and jitter, retrying only transient
// remote-network failures (including a per-attempt context.DeadlineExceeded while ctx is live).
// A permanent error or parent context cancellation returns immediately without sleeping. When an
// explicit AttemptTimeout or WithRemoteAttemptTimeout opt-in is positive, each attempt receives a
// derived context bounded by it; otherwise fn receives the caller's ctx unchanged. The parent ctx
// stays live so a timed-out attempt can be retried while a canceled parent stops the loop.
func RetryRemoteGit(ctx context.Context, opts RemoteRetryOptions, operation string, secrets []string, fn func(context.Context) error) error {
	return retryRemoteGit(ctx, opts, operation, secrets, fn)
}

func retryRemoteGit(ctx context.Context, opts RemoteRetryOptions, operation string, secrets []string, fn func(context.Context) error) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if fn == nil {
		return nil
	}
	resolved := resolveRemoteRetry(opts)
	attemptTimeout := resolved.AttemptTimeout
	if attemptTimeout <= 0 {
		attemptTimeout = remoteAttemptTimeoutFromContext(ctx)
	}
	var lastErr error
	for attempt := 1; attempt <= resolved.MaxAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		attemptCtx := ctx
		var cancelAttempt context.CancelFunc = func() {}
		if attemptTimeout > 0 {
			attemptCtx, cancelAttempt = context.WithTimeout(ctx, attemptTimeout)
		}
		err := fn(attemptCtx)
		cancelAttempt()
		if err == nil {
			return nil
		}
		lastErr = err
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if !retryableRemoteGitError(ctx, err) || attempt >= resolved.MaxAttempts {
			return err
		}
		backoff := remoteRetryBackoff(resolved, attempt)
		slog.Warn("git remote operation failed; retrying",
			"operation", operation,
			"attempt", attempt,
			"max_attempts", resolved.MaxAttempts,
			"backoff", backoff,
			"error", redactSecrets(err.Error(), secrets),
		)
		if sleepErr := resolved.Sleep(ctx, backoff); sleepErr != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			return sleepErr
		}
	}
	return lastErr
}

// runRemoteGit is the single retry owner for remote-network Git operations (ls-remote, fetch,
// push). Each invocation keeps its own attempt/backoff progression, so a fetch and a later push
// never share or exhaust each other's budget. Local repository/usage commands stay on runGit and
// are never retried.
func (a *CLIAdapter) runRemoteGit(ctx context.Context, workDir string, env, secrets []string, args ...string) (string, string, int, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	operation := ""
	if len(args) > 0 {
		operation = args[0]
	}
	stdout, stderr, exitCode := "", "", -1
	err := retryRemoteGit(ctx, a.remoteRetry, operation, secrets, func(attemptCtx context.Context) error {
		var callErr error
		stdout, stderr, exitCode, callErr = a.runGit(attemptCtx, workDir, env, secrets, args...)
		return callErr
	})
	return stdout, stderr, exitCode, err
}
