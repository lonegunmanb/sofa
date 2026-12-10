# Tasks — Fix Issue #53

## Story 1 (P1) — Transient remote errors retry with bounded backoff

- [x] T001 Write failing Tier 1 tests in `internal/git/cli_retry_test.go`: transient SSH disconnect
  (`Connection closed by UNKNOWN port 65535`) succeeds on a later attempt with one recorded backoff.
- [x] T002 Write failing classifier tests covering every transient SSH/transport and HTTPS/server
  allowlist pattern, plus a bare `failed to push some refs` rejection that must not retry.
- [x] T003 Add `RemoteRetryOptions` + `CLIAdapterOptions.RemoteRetry` and the `runRemoteGit` wrapper
  with defaults (4 attempts, 1s initial, 12s cap, half-to-full jitter, ctx-aware sleep) and
  structured `slog.Warn` retry logging with redacted error text.
- [x] T004 Route `ls-remote`, `fetch`, and `push` call sites (`lsRemoteBranchSHA`,
  `PrepareWorkspace`, `CommitAllAndPush`, `PushCommit`, `AnchorBranchesAtCommits`,
  `lsRemoteBranchTips`, `BranchContainsSHA`, `DeleteRemoteBranch`, `fetchIsolatedRef`) through
  `runRemoteGit`.

## Story 2 (P1) — Deterministic failures fail fast

- [x] T005 Write failing tests for `non-fast-forward`, `stale info`,
  `Permission denied (publickey)`, and `Repository not found`: exactly one invocation, zero sleeps.
- [x] T006 Implement the hard deterministic pattern list (CAS/auth/not-found/HTTP 40x) ahead of the
  transient allowlist, including `The requested URL returned error: 403` despite `unable to access`.

## Story 3 (P2) — Exhaustion and cancellation semantics

- [x] T007 Write failing tests: exhausting the budget returns the final error after the configured
  attempts/backoffs, and context cancellation during backoff returns `ctx.Err()` immediately.
- [x] T008 Implement the bounded loop, exponential cap, and ctx-aware sleep/cancellation returns.

## Verification

- [x] T009 Run the targeted retry tests and the full `internal/git` package tests.
- [x] T010 Run `go run ./scripts/check-go-quality.go`.
- [x] T011 Write `/.sofa/artifacts/summary.md`.
