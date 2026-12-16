# Tasks — Slice 220

- [x] T001 Create Spec-First artifacts (`spec.md`, `plan.md`, `tasks.md`) for slice 220.
- [x] T002 Red: add `nib/session/read_budget_test.go` covering rotating read cap, compound pure-read probation exemption, once-per-snapshot verifier refill, no-op write, Python bypass probation lock, read-only/protocol exemptions, snapshot dedup, and shell classification; run and confirm expected failure.
- [x] T003 Implement `nib/session/workspace_probe.go` with `WorkspaceSnapshot`, `WorkspaceProbeRequest`, `WorkspaceProbe`, `ShellCommandClass`, and `ClassifyShellCommand` using small helpers and `"git "` prefix matching only.
- [x] T004 Implement `nib/session/read_budget.go` with `CappedReadOnlyBucket`, exemption helpers, probation gate, verifier refill, digest mutation reset, `SnapshotReadDedup`, and `BuildCanonicalReadKey`.
- [x] T005 Green: run `go test ./nib/session/... -count=1` and fix failures until all slice tests pass.
- [x] T006 Refactor and verify complexity/helper sizes remain within `funlen <= 80` and `gocognit <= 30` with no `//nolint`; run `go test ./nib/session -run TestProductionFilesNeverInvokeGit -count=1`.
- [x] T007 Run acceptance gates: `go test ./nib/session/... -count=1`, `go run ./cmd/hookspurity ./nib/...`, and `go run ./scripts/check-go-quality.go`.
- [x] T008 Write the factual implementation and verification summary to `/.sofa/artifacts/summary.md`.
- [x] T009 QC-001: classify verifiers by command invocation rather than argument text, and add read-argument classification, zero-token denial/probation, read-key, and no-refill regression tests.
- [x] T010 QC-002: use quote-aware shell-word parsing for leading assignments, `cd`/`pushd`, `-C <dir>`, and write detection; add quoted-prefix and hidden in-place write regression tests.
- [x] T011 QC-003: extract separator recognition helpers from the segment splitter to satisfy the slice-specific helper-length target.
- [x] T012 QC-004: preserve quoted argument contents and newline/compound separators in exec read keys while collapsing redundant inter-word spacing; add distinct-key collision regression tests.
- [x] T013 Re-run slice tests, `TestProductionFilesNeverInvokeGit`, `golangci-lint`, `hookspurity`, and `go run ./scripts/check-go-quality.go` after the QC rework.
