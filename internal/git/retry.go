package git

import (
	"context"
	"log/slog"
	"math/rand/v2"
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
// capped at 12s, and half-to-full random jitter. Tests inject Sleep (and usually Jitter) so they
// exercise the retry state machine without real waiting.
type RemoteRetryOptions struct {
	// MaxAttempts is the total number of tries, including the first. Values <= 0 default to 4.
	MaxAttempts int
	// InitialBackoff is the delay before the second attempt. Values <= 0 default to 1s.
	InitialBackoff time.Duration
	// MaxBackoff caps the exponential delay before jitter. Values <= 0 default to 12s.
	MaxBackoff time.Duration
	// Sleep waits for delay while honoring ctx cancellation. Nil uses a real ctx-aware timer.
	Sleep func(ctx context.Context, delay time.Duration) error
	// Jitter maps the capped exponential delay to the actual wait. Nil uses half-to-full jitter.
	Jitter func(delay time.Duration) time.Duration
}

// transientRemoteGitErrorPatterns is the explicit, case-insensitive allowlist of transport and
// server failures that are worth retrying. Deterministic local/CAS/auth failures deliberately do
// not appear here.
var transientRemoteGitErrorPatterns = []string{
	// SSH / transport.
	"connection closed by",
	"connection reset by peer",
	"broken pipe",
	"kex_exchange_identification",
	"ssh_exchange_identification",
	"connection timed out",
	"operation timed out",
	"could not resolve host",
	"temporary failure in name resolution",
	"network is unreachable",
	"early eof",
	"unexpected disconnect while reading sideband packet",
	"the remote end hung up unexpectedly",
	// HTTPS / server.
	"http 500",
	"http 502",
	"http 503",
	"http 504",
	"the requested url returned error: 50",
	"unable to access",
	"tls handshake timeout",
	"ssl_connect",
}

// nonRetryableRemoteGitErrorPatterns are deterministic rejections that must fail immediately,
// even if the same output also contains a generic transient phrase such as "unable to access"
// (Git's HTTPS auth/permission failures are reported exactly that way).
var nonRetryableRemoteGitErrorPatterns = []string{
	"stale info",
	"non-fast-forward",
	"permission denied (publickey)",
	"authentication failed",
	"repository not found",
	"http 401",
	"http 403",
	"http 404",
	"the requested url returned error: 401",
	"the requested url returned error: 403",
	"the requested url returned error: 404",
}

// isTransientRemoteGitError reports whether err is a retryable remote-network failure. A hard
// deterministic rejection always wins over a transient phrase in the same output.
func isTransientRemoteGitError(err error) bool {
	if err == nil {
		return false
	}
	text := strings.ToLower(err.Error())
	for _, pattern := range nonRetryableRemoteGitErrorPatterns {
		if strings.Contains(text, pattern) {
			return false
		}
	}
	for _, pattern := range transientRemoteGitErrorPatterns {
		if strings.Contains(text, pattern) {
			return true
		}
	}
	return false
}

func (a *CLIAdapter) remoteRetryConfig() RemoteRetryOptions {
	var opts RemoteRetryOptions
	if a != nil {
		opts = a.remoteRetry
	}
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

// runRemoteGit is the retry boundary for remote-network Git operations (ls-remote, fetch, push).
// Local repository/usage commands stay on runGit and are never retried.
func (a *CLIAdapter) runRemoteGit(ctx context.Context, workDir string, env, secrets []string, args ...string) (string, string, int, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	opts := a.remoteRetryConfig()
	operation := ""
	if len(args) > 0 {
		operation = args[0]
	}

	var stdout, stderr string
	var exitCode int
	var err error
	for attempt := 1; attempt <= opts.MaxAttempts; attempt++ {
		stdout, stderr, exitCode, err = a.runGit(ctx, workDir, env, secrets, args...)
		if err == nil {
			return stdout, stderr, exitCode, nil
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return stdout, stderr, exitCode, ctxErr
		}
		if !isTransientRemoteGitError(err) {
			return stdout, stderr, exitCode, err
		}
		if attempt >= opts.MaxAttempts {
			return stdout, stderr, exitCode, err
		}

		backoff := remoteRetryBackoff(opts, attempt)
		slog.Warn("git remote operation failed; retrying",
			"operation", operation,
			"attempt", attempt,
			"max_attempts", opts.MaxAttempts,
			"backoff", backoff,
			"error", redactSecrets(err.Error(), secrets),
		)
		if sleepErr := opts.Sleep(ctx, backoff); sleepErr != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return stdout, stderr, exitCode, ctxErr
			}
			return stdout, stderr, exitCode, sleepErr
		}
	}
	return stdout, stderr, exitCode, err
}
