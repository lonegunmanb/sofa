# Tasks — QC Severity and Review Ledger

Legend: **RED** means write and run the failing test before implementation.

## Phase 1 — Ledger and Protocol

- [X] T001 **RED** Add `internal/session/qc_ledger_severity_test.go` covering suggestion/blocker verdicts, downgrade, invalid-severity atomicity, round/history snapshot restore, legacy severity normalization, deterministic history formatting, and protocol schema/description.
- [X] T002 **GREEN** Extend `internal/session/qc_ledger.go` with severity constants, issue fields, current round, blocker snapshot, downgrade, negotiation append, history formatting, verdict rules, and restore normalization.
- [X] T003 **GREEN** Update `internal/session/protocol_tools.go` severity JSON schema and blocker-aware verdict description.

## Phase 2 — HCL and Archive Schema

- [X] T004 **RED** Extend `internal/worker/spec/worker_test.go` and `dynamic_test.go` for default `10`, `0`, null, negative, fractional, and string values in both `qc {}` and object-form `dynamic_worker.qc`.
- [X] T005 **RED** Extend `internal/planner/export_test.go` and `internal/applyeval/eval_test.go` for archive export/load, delayed dynamic worker values, invalid values, and missing-field legacy fallback.
- [X] T006 **GREEN** Add `DefaultMaxQCNegotiationRounds`, `QCConfig.MaxQCNegotiationRounds`, schema validation, deferred rendering, planner encoding, and apply-time default/validation.
- [X] T007 Update `docs/hcl-contract.md` with the new field and blocker/suggestion semantics.

## Phase 3 — Recovery Prompt Injection

- [X] T008 **RED** Extend `internal/worker/runner/runner_test.go` to prove unresolved blockers and review history are injected into the first recovered Work prompt, while empty, resolved, and suggestion-only ledgers do not change it.
- [X] T009 **GREEN** Update `internal/worker/runner/worker_runner.go` to call `SetCurrentRound` before each QC round and append recovered blocker context only after successful ledger restore.

## Phase 4 — Verification

- [X] T010 Run the targeted package tests and capture Red/Green evidence.
- [X] T011 Run `gofmt -l .` and confirm empty output.
- [X] T012 Run `go vet ./...`.
- [X] T013 Run `go test ./internal/... ./cmd/... ./pkg/... -count=1`.
