# Tasks — Slice 213a

- [x] T001 Inspect `contracts/actors/merge_spec.go`, merge actor adapters, `nib/client`, `nib/actor/task`, and `sofa.merge.v1` payload.
- [x] T002 Define task-backed merge contract types and effects replacing ProcessRegistry slot/release actions.
- [x] T003 Implement `nib/client` submission, tracking, cancellation, and three-step `AckTaskTerminal` adapter.
- [x] T004 Update merge actor DTOs/control projection and reconciliation flows.
- [x] T005 Regenerate `internal/actor/gen/merge/` via `sofa-spec-gen`.
- [x] T006 Regenerate TLA+ model and `proofs.lock.json` via `scripts/verify-tla.sh` without `--force`.
- [x] T007 Add/adjust tests for client submission, terminal ack ordering, cancellation, and zero registry direct calls.
- [x] T008 Run targeted tests, `nibboundary`, and `go run ./scripts/check-go-quality.go`.
- [x] T009 Write factual implementation summary to `/.sofa/artifacts/summary.md`.
- [x] T010 Repair QC-011: fail closed as dedupe-eligible `RESULT_UNKNOWN` when an expired cancellation task is missing, emit the durable notice, keep fresh misses and confirmed cancellation distinct, and verify same-key replay produces one total submission.
- [x] T011 Repair QC-012: retire `merge-slot-retry` after queue drain, queued cancellation, and stale empty-queue recovery while preserving turn-locked refill protection and verifying active scheduler state.
