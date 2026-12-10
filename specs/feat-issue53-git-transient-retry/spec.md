# Fix Issue #53 — Bounded retry with backoff for transient remote Git errors

## Problem

`internal/git.CLIAdapter` executes every remote interaction (`ls-remote`, `fetch`, `push`) exactly
once. A short SSH/network blip or an HTTPS 5xx response therefore surfaces as a permanent failure
to the worker/run even though an immediate retry would succeed. Conversely, retrying blindly would
be wrong: compare-and-swap rejections, authentication failures, and local repository/usage errors
are deterministic and must never be retried.

## Goals

1. Wrap every remote-network Git invocation behind a bounded exponential-backoff+jitter retry:
   - `ls-remote`: `ResolveBranchSHA`, `BranchContainsSHA`, `DeleteRemoteBranch`, anchor tip probes.
   - `fetch`: `PrepareWorkspace`, `BranchContainsSHA`, `IntegrateCandidate`/`RebaseCandidate`,
     anchor publication.
   - `push`: `CommitAllAndPush`, `PushCommit`, `AnchorBranchAtCommit(s)`, `DeleteRemoteBranch`.
2. Retry only an explicit, case-insensitive allowlist of transient transport/server patterns:
   - SSH/transport: `connection closed by`, `connection reset by peer`, `broken pipe`,
     `kex_exchange_identification`, `ssh_exchange_identification`, `connection timed out`,
     `operation timed out`, `could not resolve host`, `temporary failure in name resolution`,
     `network is unreachable`, `early eof`,
     `unexpected disconnect while reading sideband packet`,
     `the remote end hung up unexpectedly`.
   - HTTPS/server: `http 500`, `http 502`, `http 503`, `http 504`,
     `the requested url returned error: 50`, `unable to access`, `tls handshake timeout`,
     `ssl_connect`.
3. Never retry deterministic failures, even if a generic transport phrase also appears:
   - CAS conflicts: `stale info`, `non-fast-forward` (and therefore a bare
     `failed to push some refs` rejection, which carries no transient transport failure);
   - auth/permission: `permission denied (publickey)`, `authentication failed`, `http 401`,
     `http 403`, `http 404`, `repository not found`, and the corresponding
     `the requested url returned error: 40x` forms;
   - local git usage/repository errors (they match no transient pattern).
4. Defaults: 4 total attempts (3 retries), 1s initial backoff, exponential doubling capped at 12s,
   with jitter in the upper half of each delay.
5. Stop before/at any backoff wait when `ctx.Done()` fires and return `ctx.Err()`.
6. Emit one structured `slog.Warn` per retry containing the redacted error text, attempt number,
   operation, and backoff duration.
7. All retry timing and sleeping is injectable via `CLIAdapterOptions` so Tier 1 tests run with
   zero real sleeping.

## Non-Goals

- No changes outside `internal/git/` production code and its tests.
- No retry for local-only Git commands (`init`, `checkout`, `commit`, `merge-base`, ...).
- No new dependency and no changes to `Adapter` interface semantics: a successful retry returns
  exactly the same stdout/stderr/exit code the single attempt would have returned.

## Acceptance Criteria

- Transient SSH disconnect (`Connection closed by UNKNOWN port 65535`) retries with backoff and the
  later successful attempt's result is returned.
- `non-fast-forward`, `stale info`, `Permission denied (publickey)`, and `Repository not found`
  fail immediately (one invocation, zero sleeps).
- Exhausting the retry budget returns the final attempt's error after the configured number of
  attempts and backoff sleeps.
- Cancelling the context during a backoff sleep aborts immediately and returns `ctx.Err()`.
- `go run ./scripts/check-go-quality.go` passes.
