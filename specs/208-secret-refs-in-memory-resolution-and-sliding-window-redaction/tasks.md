# Tasks: Slice 208

## Spec-First Artifacts

- [x] T001 Author `spec.md`, `plan.md`, and `tasks.md` for Slice 208.

## Red Tests

- [x] T002 Write failing tests in `nib/worker/secrets/resolver_test.go` for
  authorized in-memory resolution, OwnerRef/Scope rejection, structured errors,
  scope exposure, `redact_only`, JSON scrubbing, and cross-8 KiB sliding-window
  redaction.
- [x] T003 Write failing tests in `nib/model/task_test.go` for strict
  `SecretRef` JSON decoding, inline plaintext field rejection, and logical
  name/source/scope validation.
- [x] T004 Write failing tests in `nib/worker/secrets_integration_test.go` for
  worker admission rejection, event sink scrubbing, outcome/checkpoint
  scrubbing, `AssignedTask` and sandbox-env zero-leak, and post-task clearing.
- [x] T005 Write failing tests in `nib/server/tasks_test.go` for submit-time
  `SecretRefs` validation, corrupted-state response protection, and REST/WS
  zero-leak assertions.

## Implementation

- [x] T006 Implement `nib/worker/secrets/resolver.go` (`SecretResolver`,
  `NamespacePolicy`, `HostResolver`, `ResolvedSecrets`, `StreamScrubber`).
- [x] T007 Implement strict `SecretRef` JSON decoding and logical/plaintext
  validation in `nib/model/task.go`.
- [x] T008 Extend `nib/worker/executor/spi.go` with `SecretAccess` and optional
  `SecretRuntime`, and integrate resolution, 8 KiB redaction, scrubbed event
  sink, scrubbed checkpoints/outcomes, and cleanup in `nib/worker/*.go`.
- [x] T009 Validate `TaskSpec.SecretRefs` and protect responses in
  `nib/server/*.go`.

## Verification and Artifacts

- [x] T010 Regenerate and review `tests/arch/testdata/nib_dependency_snapshot.json`
  for `nib/worker/secrets`.
- [x] T011 Run focused tests (`go test ./nib/worker/... ./nib/redact/...`),
  `go run ./cmd/nibboundary ./nib/...`, and `go run ./scripts/check-go-quality.go`.
- [x] T012 Write the factual change and verification summary to
  `specs/208-secret-refs-in-memory-resolution-and-sliding-window-redaction/summary.md`
  and `/.sofa/artifacts/summary.md`.

## QC-001 Rework (Cross-Event Stream Redaction)

- [x] T013 Add failing `nib/redact/redactor_test.go` coverage for
  `ScrubStreamPrefix` across split, prefix-overlapping, 8 KiB-boundary, and
  arbitrary-chunk streams.
- [x] T014 Add a failing `nib/worker/secrets_integration_test.go` regression
  where one secret crosses the payload boundary of two consecutive
  `EventSink.Emit` calls (including re-requesting `Runtime.Events()`) and
  assert no emitted payload contains constructible secret parts while JSON
  payloads remain valid.
- [x] T015 Implement `redact.Redactor.ScrubStreamPrefix` and switch
  `secrets.StreamScrubber.Write` to prefix-aware holdback while preserving
  `ScrubStreamChunk` behavior.
- [x] T016 Implement the task-scoped stateful `scrubbingEventSink` in
  `nib/worker/events.go`, wire it through `taskRuntime`/`runTask`, and clear
  stream state on task exit.
- [x] T017 Re-run focused tests, `nibboundary`, and
  `go run ./scripts/check-go-quality.go`, then update the slice summary.

## QC-002 Rework (Final Stream Tail Flush)

- [x] T018 Add failing `nib/worker/secrets_integration_test.go` coverage where
  a non-secret final suffix matches a prefix of a registered secret across JSON
  object, top-level JSON string, and raw fragment payloads, asserting the full
  text survives task completion.
- [x] T019 Add `TestWorkerFinalTailRedactsSecretHeldByLongerPrefix` proving a
  held tail that is itself a complete overlapping secret is scrubbed on
  finalization rather than emitted raw.
- [x] T020 Implement stream-aware `scrubbingEventSink.Finalize(ctx)` that
  flushes each stream through `StreamScrubber.Flush`, emits non-empty scrubbed
  tails at the original event type and payload path, zeroes raw buffers, clears
  stream state, closes the sink, and ignores late events; wire
  `taskRuntime.finalizeEvents` after executor completion and before settlement.
- [x] T021 Add `TestScrubbingEventSinkFinalizeClearsStateAndRejectsLateEvents`
  covering buffer clearing, sink closing, finalize idempotency, and late-event
  rejection.
- [x] T022 Re-run focused tests, `nibboundary`, and
  `go run ./scripts/check-go-quality.go`, then update the slice summary.
