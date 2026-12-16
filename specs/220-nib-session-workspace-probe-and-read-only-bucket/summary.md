# Slice 220 Summary — `nib/session` Workspace Probe, Capped Read-Only Bucket, and Snapshot Read Dedup

## Implemented

- Added `nib/session/workspace_probe.go`: `WorkspaceSnapshot`, `WorkspaceProbeRequest`,
  `WorkspaceProbe`, `ShellCommandClass`, and `ClassifyShellCommand`. The classifier
  splits compound commands on `&&`, `||`, `;`, `|`, and newline while ignoring quoted
  separators, parses quote-aware shell words so quoted assignment values and
  `-C <dir>` arguments stay intact, strips leading `KEY=VAL` and `cd`/`pushd`
  segments, detects write redirections and in-place writes from the same parsed words,
  and classifies verifier invocations without matching verifier names inside read
  arguments. Read-only version-control matching uses the `"git "` prefix constant and
  no standalone `"git"` literal.
- Added `nib/session/read_budget.go`: `CappedReadOnlyBucket` (cap 35, one 15-token
  verifier refill per digest, 2 probation passes per digest, soft warning at `<=10`,
  digest baseline/mutation reset, `CallsSinceLastMutation`, read-only role and
  protocol-tool exemptions) and `SnapshotReadDedup` (canonical read keys, second-read
  notice, third-read block, digest-change reset). Exec read keys canonicalize parsed
  shell words and separators, preserving quoted argument contents and newline/compound
  boundaries while collapsing redundant inter-word whitespace.
- Added `nib/session/read_budget_test.go`: all seven required test groups, the
  shell-command classifier table, and QC rework regressions for read-argument verifier
  text, quoted prefixes/hidden writes, and distinct exec-query keys.
- Added Spec-First artifacts under
  `specs/220-nib-session-workspace-probe-and-read-only-bucket/`.

## QC Rework

- QC-001: verifier classification now inspects the parsed command invocation (including
  compound segments and supported wrappers), never argument text in a read command.
  Regression tests cover classification, zero-token denial without probation, read
  keys, and absence of verifier refill for `rg pytest .`,
  `cat scripts/check-go-quality.go`, and `git log --grep=vitest`.
- QC-002: replaced whitespace splitting with quote-aware shell-word parsing for leading
  assignments, `cd`/`pushd`, `-C <dir>`, and write detection. Regression tests cover
  `cd repo && ENV='two words' sed -n '1,80p' file`,
  `git -C 'my repo' status`, and the hidden in-place write in
  `go test ./... && ENV='two words' sed -i 's/a/b/' file`.
- QC-003: split segment separation and separator-width recognition into small helpers
  (`splitShellSegmentsWithSeparators`, `shellSegmentSeparatorWidth`) so helpers remain
  below the slice-specific 40-line target.
- QC-004: distinct quoted arguments (`cat 'a  b'` vs `cat 'a b'`, `rg 'x  y'` vs
  `rg 'x y'`) and newline-separated commands (`cat a\ncat b` vs `cat a cat b`) now
  produce distinct read keys, while equivalent inter-word spacing still shares a key.

## Scope and Boundaries

- Changes restricted to `nib/session/**` and `specs/220-nib-session-workspace-probe-and-read-only-bucket/**`.
- No modifications to `gates.go`, `checkpoint_watchdog.go`, `runner.go`, `internal/**`,
  `plugins/**`, or `nib/worker/**`.
- No `os/exec`, `sofa/internal/...`, `hcl`/`cty`/`golden`, or standalone `"git"` literal
  in `nib/session` production files; no workflow-specific directory or extension hardcoding.
- No `//nolint` suppressions added; `golangci-lint` reports 0 issues.

## Verification

- Red confirmed: `go test ./nib/session/... -count=1` failed before implementation with
  missing `CappedReadOnlyBucket` symbols; QC-001/002/004 regressions were also observed
  failing before their fixes.
- `go test ./nib/session/... -count=1` — PASS.
- `go test ./nib/session -run 'TestProductionFilesNeverInvokeGit|TestCappedReadOnlyBucket|TestSnapshotReadDedup|TestClassifyShellCommand' -count=1` — PASS.
- `gofmt -d nib/session/workspace_probe.go nib/session/read_budget.go nib/session/read_budget_test.go` — clean.
- `golangci-lint` (including `./nib/...`) — PASS (`0 issues.`).
- `go run ./cmd/hookspurity ./nib/...` — PASS.
- `go run ./scripts/check-go-quality.go` — PASS (gofmt, go vet, nibboundary,
  golangci-lint, full `go test ./... -count=1 -p 1`).
- New slice tests ran without skips.
