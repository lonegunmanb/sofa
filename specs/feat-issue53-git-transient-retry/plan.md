# Plan — Fix Issue #53

## Research / contract facts (verified in repo)

- `internal/git/cli.go` already funnels every Git subprocess through
  `(*CLIAdapter).runGit`, and `runGitHook` is a package-internal seam that replaces the real
  subprocess in Tier 1 tests.
- Every remote call site is an explicit `runGit(..., "ls-remote" | "fetch" | "push", ...)`:
  `lsRemoteBranchSHA`, `PrepareWorkspace`, `CommitAllAndPush`, `PushCommit`,
  `AnchorBranchesAtCommits`, `lsRemoteBranchTips`, `BranchContainsSHA`, `DeleteRemoteBranch`,
  and `fetchIsolatedRef`.
- `ResolveBranchSHA` / `BranchContainsSHA` / `DeleteRemoteBranch` / anchors already share the
  `lsRemoteBranchSHA` and `lsRemoteBranchTips` helpers, so wrapping those helpers covers them.
- Errors returned by `runGit` are already `args[0]`-prefixed and include redacted stderr detail,
  which is exactly the text the classifier and log message need.
- Repository already uses `log/slog` for structured warnings and `math/rand/v2` for jitter.

## Design

### New file `internal/git/retry.go`

- `RemoteRetryOptions`:
  - `MaxAttempts int` (total attempts; <=0 → 4),
  - `InitialBackoff time.Duration` (<=0 → 1s),
  - `MaxBackoff time.Duration` (<=0 → 12s),
  - `Sleep func(context.Context, time.Duration) error` (nil → timer honoring ctx),
  - `Jitter func(time.Duration) time.Duration` (nil → half-to-full random jitter).
- `CLIAdapterOptions.RemoteRetry RemoteRetryOptions`; stored on `CLIAdapter`.
- `isTransientRemoteGitError(error) bool`:
  1. lowercase the full error text;
  2. return `false` if any hard deterministic pattern (CAS/auth/not-found/HTTP 40x) matches;
  3. return `true` if any transient allowlist pattern matches;
  4. otherwise `false`. A bare `failed to push some refs` therefore never retries, while the same
     rejection accompanied by `connection reset by peer` does (the hard list does not include it).
- `(*CLIAdapter).runRemoteGit(...)`: loop `runGit`, return immediately on success, on non-transient
  error, or when the budget is exhausted; log a redacted `slog.Warn` before each backoff and call
  the injected sleep. If the sleep reports an error or the context is cancelled, return `ctx.Err()`.
- Backoff for attempt N (1-based): `InitialBackoff << (N-1)`, capped at `MaxBackoff`, then jitter.

### Wire-up in `internal/git/cli.go`

Replace the remote-network `runGit` calls in `lsRemoteBranchSHA`, `PrepareWorkspace`,
`CommitAllAndPush`, `PushCommit`, `AnchorBranchesAtCommits` (fetch + push), `lsRemoteBranchTips`,
`BranchContainsSHA` (fetch), `DeleteRemoteBranch`, and `fetchIsolatedRef` with `runRemoteGit`.
All local Git commands stay on `runGit`.

## Constitution Check

- Spec-First: this directory (`spec.md` / `plan.md` / `tasks.md`).
- TDD: Red tests are authored before production code; Green/Refactor follow.
- Scope: only `internal/git/` plus specs and the required summary artifact.
- No upstream capability is re-implemented; this is a thin CLI-adapter transport policy.

## Verification

- `go test ./internal/git -run 'TestCLIAdapterRemoteGit|TestIsTransientRemoteGitError' -count=1`
- `go test ./internal/git -count=1`
- `go run ./scripts/check-go-quality.go`
