# Slice 220 — `nib/session` Workspace Probe, Capped Read-Only Bucket, and Snapshot Read Dedup

## Overview

Add the pure-memory, workflow-agnostic foundations for read-loop protection to
`nib/session`: an abstract workspace fingerprint probe, a composite shell-command
classifier, a capped read-only exploration bucket with a two-pass probation gate,
and a per-snapshot duplicate-read lock. This slice creates only new files; wiring
into `GateController`, `checkpoint_watchdog.go`, and `runner.go` is deferred to
slice 221.

## Requirements

1. **Workspace probe contract (`nib/session/workspace_probe.go`)**
   - Define `WorkspaceSnapshot` with `Digest`, `ChangedFiles`, `DiffStat`,
     `RecentCommits`, and `StatusShort` fields exactly as specified by blueprint 220.
   - Define `WorkspaceProbeRequest{IncludeHandoffDetails bool}` and the
     `WorkspaceProbe` interface with
     `Snapshot(ctx context.Context, req WorkspaceProbeRequest) (WorkspaceSnapshot, error)`.
   - Define `ShellCommandClass` with `ShellCommandUnknown`, `ShellCommandPureRead`,
     and `ShellCommandVerifier`.
   - Implement `ClassifyShellCommand(raw string) ShellCommandClass`:
     - Split on `&&`, `||`, `;`, `|`, and newline while ignoring separators inside
       single or double quotes.
     - Parse each segment into quote-aware shell words so quoted values remain intact
       when consuming leading `KEY=VALUE` assignments, recognizing `cd`/`pushd`
       directory-change helper segments, reading `-C <dir>` arguments, and detecting
       writes. A command containing only `cd`/`pushd` is `ShellCommandPureRead`.
     - Treat file-writing redirections/operators (`>`, `>>`, `tee`, `sed -i`,
       `perl -pi`, `gofmt -w`, `gopls rename -w`) as `ShellCommandUnknown`.
     - Classify explicit pure-view commands (`cat`, `sed -n`, `head`, `tail`,
       `rg`, `grep`, `find`, `ls`, `tree`, `wc`, `stat`, `file`, `go doc`,
       `go list`, read-only `gopls` queries, and read-only version-control
       subcommands) as `ShellCommandPureRead` only when every effective segment is
       pure-read. Version-control matching must use `"git "` with trailing space
       and must never contain a standalone `"git"` literal.
     - Classify commands whose command invocation is a verifier (`go test`, `go vet`,
       `go build`, `go run` of a verifier tool, `golangci-lint`, `hookspurity`,
       `nibboundary`, `check-go-quality`, `pytest`, `uv run pytest`,
       `python -m pytest`, `cargo test`, `cargo check`, `npm test`, `pnpm test`,
       `vitest`, `tsc --noEmit`) as `ShellCommandVerifier` unless a write redirection
       was found. Verifier names appearing only in read-command arguments must never
       trigger verifier classification.
     - Never hardcode workflow-specific directories or file extensions such as
       `specs/`, `.md`, or `.go`.

2. **Capped read-only bucket (`nib/session/read_budget.go`)**
   - Define `DefaultReadOnlyCallCap = 35`, `DefaultVerifierRefillTokens = 15`,
     `DefaultReadOnlySoftWarnTokens = 10`, and
     `DefaultProbationPassesPerDigest = 2`.
   - `IsExemptSession(role, permissionMode string) bool` returns true for read-only
     roles `qc`, `expert1`, `expert2`, `qc-negotiation` and for
     `permissionMode == "read_only"` (case-insensitive, trimmed).
   - `IsExemptProtocolTool(toolName string) bool` covers `sofa_checkpoint`,
     `sofa_complete_work`, `sofa_request_decision`, `sofa_post_message`,
     `sofa_pause`, `sofa_pause_for_human`, `sofa_escalate`,
     `sofa_qc_submit_verdict`, `sofa_qc_report_issue`, `sofa_qc_respond_review`,
     `sofa_qc_resolve_disputes`, and `sofa_arbitrator_submit_opinion`.
   - `Admit(cat runtime.ToolCategory, toolName, commandPreview string)` returns
     `(allow, denyReason, consumedProbation)`:
     - Exempt sessions and protocol tools always allow without consuming probation.
     - While tokens remain, allow without pre-emptive regex rejection.
     - At zero tokens: allow writes; deny reads and pure-read `EXEC` commands with
       `BLOCKED` without consuming probation; allow remaining `EXEC`/unspecified
       calls using up to two probation passes; deny with `BLOCKED` afterwards.
   - `Settle(succeeded bool, newDigest, commandPreview string, isProtocol bool)`
     returns `(advisory, mutated)`:
     - Exempt sessions and protocol calls are no-ops.
     - A changed non-empty digest is `WorktreeMutated`: reset tokens to cap,
       `CallsSinceLastMutation` to zero, and probation/verifier state.
     - Establish the first non-empty digest as a baseline without treating it as a
       mutation.
     - A fresh successful verifier command on the current digest refills up to 15
       tokens once per snapshot and resets probation without resetting
       `CallsSinceLastMutation`.
     - Every other non-protocol call (including failed commands without physical
       mutation) consumes one token (floor zero) and increments
       `CallsSinceLastMutation`; while remaining tokens are in `1..10`, emit the
       objective `[HARNESS BUDGET]` countdown advisory.
   - `SeedInitialDigest(digest string)` establishes the initial snapshot baseline.

3. **Snapshot duplicate-read lock (`nib/session/read_budget.go`)**
   - Implement `BuildCanonicalReadKey(cat runtime.ToolCategory, toolName string, argsJSON []byte, commandPreview string) (string, bool)`:
     - For `ToolCategoryRead` or known read-only built-in tools, normalize JSON
       argument whitespace/key order and return `"read:" + lowercase toolName + ":" + canonicalArgs`.
     - For pure-read `ToolCategoryExec` commands, parse shell words and recognized
       command separators, collapse only redundant inter-word whitespace, preserve
       quoted argument contents and newline/compound-command separators, and return
       `"exec:" + normalizedCommand`. Distinct quoted arguments or commands separated
       by newlines must not collide with different queries.
     - Return `("", false)` for all non-read calls.
   - `SnapshotReadDedup` methods:
     - `OnDigestChanged(newDigest string)` clears counts and records the digest when it changes.
     - `CheckBefore(key string)` allows the first two checks and denies the third
       with the exact `BLOCKED: Duplicate read of unchanged workspace state...` message.
     - `RecordAfter(key string)` increments the count and returns the
       `[HARNESS NOTICE]` warning when the count reaches two.
   - Duplicate-read protection applies to read-only roles too.

4. **Boundaries and non-goals**
   - `nib/session` must never import `os/exec`, `sofa/internal/...`, `hcl`, `cty`,
     or `golden`, and production files must never contain a standalone `"git"`
     string literal.
   - Do not modify `gates.go`, `checkpoint_watchdog.go`, `runner.go`, `internal/**`,
     `plugins/**`, or `nib/worker/**`.
   - All production functions must stay within `.golangci.yml` gates
     (`funlen <= 80`, `gocognit <= 30`) without `//nolint` suppression.

## Acceptance Criteria

- `TestCappedReadOnlyBucket_RotatingReadsWarnAndBlockAt35` verifies non-repeating
  rotating reads warn from 25th call through remaining `1/35` and the 36th call is
  denied with `BLOCKED`.
- `TestCappedReadOnlyBucket_CompoundPureReadDoesNotBurnProbationPass` verifies
  compound `cd`/env/prefixed pure reads are fast-denied at zero tokens without
  consuming probation, while a compound verifier is admitted and refills 15 tokens.
- `TestCappedReadOnlyBucket_VerifierRefillsOncePerSnapshotAndNoOpWriteDoesNotRefill`
  verifies once-per-digest verifier refill, no refill for an unchanged-digest write,
  and a full 35-token reset on digest mutation.
- `TestCappedReadOnlyBucket_PythonReadBypassLockedAfterTwoProbationPasses` verifies
  two probation admits, then complete `EXEC` lock while writes and protocol tools
  remain allowed.
- `TestCappedReadOnlyBucket_ReadOnlyRolesAndProtocolToolsExempt` verifies read-only
  roles and `read_only` permission run 200 calls with zero denials, and protocol
  tools remain allowed at zero tokens.
- `TestCappedReadOnlyBucket_ReadArgumentsNeverTriggerVerifierRefill` verifies read
  arguments containing verifier-like text classify as pure reads, receive read keys,
  fast-deny at zero tokens without probation, and never refill the verifier budget.
- `TestCappedReadOnlyBucket_QuotedPrefixesDoNotSpendProbation` verifies quoted
  assignment values and quoted `-C <dir>` paths remain explicit reads, while an
  in-place write hidden after a compound verifier is still classified as a write.
- `TestSnapshotReadDedup_WarnsOnSecondBlocksOnThirdResetsOnMutation` verifies
  canonical keys, warning on the second read, blocking on the third, digest-reset
  unlocking, and read-only role inclusion.
- `TestSnapshotReadDedup_DistinctExecQueriesDoNotCollide` verifies distinct quoted
  arguments and newline-separated commands receive distinct keys while equivalent
  inter-word spacing shares a key.
- `TestClassifyShellCommand` covers compound pure reads, verifier commands, write
  redirections, and version-control read commands without any standalone `"git"` literal.
- Existing `TestProductionFilesNeverInvokeGit` passes with zero AST violations.
- `go test ./nib/session/... -count=1`, `go run ./cmd/hookspurity ./nib/...`, and
  `go run ./scripts/check-go-quality.go` all pass.
