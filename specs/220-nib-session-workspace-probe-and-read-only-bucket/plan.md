# Plan — Slice 220

## Technical Context

- Package: `nib/session` (pure core, no external dependencies)
- New files:
  - `nib/session/workspace_probe.go`
  - `nib/session/read_budget.go`
  - `nib/session/read_budget_test.go`
- Runtime dependency for category enum:
  `github.com/lonegunmanb/sofa/nib/harness/runtime` (already imported by
  `nib/session/gates.go`)
- Reuses existing `isReadOnlyCheckpointRole` and `isReadOnlyBuiltInTool` helpers
  without modifying their files.
- Spec artifacts: `specs/220-nib-session-workspace-probe-and-read-only-bucket/`

## API Design

### Workspace probing and shell classification

- `WorkspaceSnapshot`, `WorkspaceProbeRequest`, `WorkspaceProbe` match blueprint 220 verbatim.
- `ClassifyShellCommand` composes small helpers:
  - `splitShellSegments` / `splitShellSegmentsWithSeparators` plus
    `shellSegmentSeparatorWidth` (quote-aware separator recognition and preservation)
  - `parseShellWords` + `shellWordBuilder` (quote-aware word parsing that preserves
    quoted values and raw argument text)
  - `stripLeadingEnvAndCdWords` + `isEnvAssignment` (consume quoted `KEY=VALUE`
    words and `cd`/`pushd` segments without splitting values at internal spaces)
  - `hasWriteRedirect` + `hasWriteCommandFlag` (redirection and in-place write
    operators evaluated on the same parsed words)
  - `isPureReadWords` + `isVersionControlReadWords` (read-only command and
    `-C <dir>` handling)
  - `isVerifierInvocation` (structured command-invocation detection covering
    compound segments and supported wrappers; argument text is never matched)
- Version-control detection matches the `"git "` prefix constant via
  `strings.HasPrefix`; no standalone `"git"` literal appears.

### Read-only bucket

- `CappedReadOnlyBucket` stores `cap`, `tokens`, `callsSinceLastMutation`,
  `probationUsed`, `verifierUsedAtDigest`, `currentDigest`, `sessionRole`, and
  `permissionMode`, protected by a mutex for standalone safety.
- Zero-value buckets lazily default to `DefaultReadOnlyCallCap` so tests and
  callers can construct either `&CappedReadOnlyBucket{}` or via
  `NewCappedReadOnlyBucket(cap, sessionRole, permissionMode)` (role/permission are
  optional variadic strings) and `SetSessionContext(role, permissionMode)`.
- Expose read-only state accessors (`Tokens`, `ProbationUsed`,
  `CallsSinceLastMutation`, etc.) for tests and slice 221's stall watchdog.
- `Admit` and `Settle` delegate to small locked helpers so every function remains
  well below `funlen <= 80` and `gocognit <= 30`.
- Package-level `IsExemptSession` and `IsExemptProtocolTool` helpers plus matching
  bucket methods keep both call styles available to slice 221 and tests.

### Snapshot duplicate-read dedup

- `SnapshotReadDedup` stores `digest` and `counts` with a mutex.
- `BuildCanonicalReadKey` canonicalizes JSON with `encoding/json` (`UseNumber`) so
  whitespace and object key ordering do not create false distinct keys.
- Pure-read exec commands use `canonicalizeShellCommand` over parsed shell words and
  `splitShellSegmentsWithSeparators`: redundant inter-word whitespace collapses,
  while quoted argument contents and newline/compound-command separators remain
  distinct so different queries do not collide.

## Approach (Red → Green → Refactor)

1. **Spec artifacts**: Write `spec.md`, `plan.md`, and `tasks.md` before production code.
2. **Red**: Add `nib/session/read_budget_test.go` with all required tests and the
   command-classifier table. Run `go test ./nib/session/... -count=1` and confirm
   failure due to missing symbols/behavior.
3. **Green — workspace probe**: Implement `nib/session/workspace_probe.go` with
   small helper functions and strict `"git "` matching.
4. **Green — read budget**: Implement `nib/session/read_budget.go` with the bucket,
   dedup lock, exemptions, and canonical key builder.
5. **Refactor**: Re-run the targeted tests; tighten helper boundaries and verify
   function lengths/cognitive complexity without `//nolint`.
6. **Verify**: Run `go test ./nib/session/... -count=1`,
   `go test ./nib/session -run TestProductionFilesNeverInvokeGit -count=1`,
   `go run ./cmd/hookspurity ./nib/...`, and
   `go run ./scripts/check-go-quality.go`; write `/.sofa/artifacts/summary.md`.

## QC Rework

- QC-001: verifier classification is driven by parsed command invocations, not
  verifier-name substrings in read arguments; regression tests cover classification,
  zero-token denial/probation, read keys, and no verifier refill.
- QC-002: replaced whitespace splitting with quote-aware shell-word parsing so quoted
  environment assignments and quoted `-C <dir>` arguments stay intact, and write
  detection runs on the same parsed words.
- QC-003: split separator recognition out of the segment splitter so helper sizes stay
  below the slice-specific 40-line target.
- QC-004: exec read-key canonicalization preserves quoted argument contents and
  newline/compound separators while collapsing only redundant inter-word spacing.

## Constitution Check

- **Spec-first**: Spec/plan/tasks are authored before production code.
- **TDD**: Tests are written and observed failing before implementation.
- **Pure core**: All new logic is deterministic in-memory state with no external processes.
- **Runtime enforcement**: Budget and dedup decisions are deterministic host-side gates.
- **Boundary safety**: `nib/session` imports only standard library plus
  `nib/harness/runtime`; zero Git/exec/`sofa/internal`/HCL/Golden dependencies.
- **Complexity gates**: Helper decomposition keeps every function below the
  `.golangci.yml` hard limits without suppressions.
- **Parallel isolation**: Changes are restricted to `nib/session/**` and
  `specs/220-nib-session-workspace-probe-and-read-only-bucket/**`.
