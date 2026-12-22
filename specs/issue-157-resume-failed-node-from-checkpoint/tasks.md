# Tasks: Resume Failed Node from Checkpoint (Issue #157)

All implementation tasks are TDD-ordered: write the failing test first, confirm it
fails for the expected reason, then implement the production change.

## Phase 1 — Resume Eligibility & Checkpoint Validation

- [ ] T001 [P] Add actor unit test for `NO_CHECKPOINT` when the task watermark
      references a worker lifecycle marker (`sofa.worker.pause`) and no completed
      checkpoint record exists. (`internal/actor/run`)
- [ ] T002 [P] Add actor unit test proving history fallback selects the newest
      completed checkpoint record when the current watermark is a lifecycle marker
      or is missing/invalid. (`internal/actor/run`)
- [ ] T003 [P] Add actor unit test proving transient task lookup (`GetTask`) and
      object-store read failures map to retryable `ErrResumeLookupTransient`
      instead of definitive `NO_CHECKPOINT`. (`internal/actor/run`)
- [ ] T004 [P] Add actor unit test for pre-upgrade persisted node state with an
      empty `WorkerMaxQCRounds` cache resolving the effective budget from the
      persisted task spec (`Worker.QC.MaxQCRounds`, e.g. 8) rather than the default.
      (`internal/actor/run`)
- [ ] T005 [P] Add actor unit test proving an accepted-but-undispatched checkpoint
      resume (module capacity full) does not leak checkpoint/QC/guidance overrides
      into a subsequent full `RerunNode`. (`internal/actor/run`)
- [ ] T006 [P] Add actor unit test proving the inherited checkpoint reference is
      retained after dispatch until a newer completed checkpoint supersedes it, so
      a resumed generation failing before its first checkpoint can be resumed again;
      and cleared on a deliberate full rerun. (`internal/actor/run`)
- [ ] T007 [P] Add server API test asserting transient checkpoint lookup errors
      return HTTP 503 with `RESUME_LOOKUP_TRANSIENT` (retryable) while
      authoritative absence/invalidity returns HTTP 409 `NO_CHECKPOINT`.
      (`internal/server`)
- [ ] T008 [P] Add server API test for board persistence failure after resume
      acceptance: the durable guidance projection fails with 503, and a retry
      idempotently reconciles a single board entry with the stable `GuidanceID`.
      (`internal/server`)
- [ ] T009 Align UI resume eligibility with the completed-record validation and
      lifecycle-marker exclusion used by the backend. (`internal/server`, `web`)

## Phase 2 — Checkpoint Sequence & Resumed Bootstrap

- [ ] T010 Add runner regression test using the real task runtime and executor:
      write checkpoint from a first generation, fail, resume and write a new
      checkpoint, fail again, resume again, and restore on a replacement worker.
      Assert nib generation watermark and checkpoint record ordinal stay
      consistent across successive restores. (`internal/worker/runner`)
- [ ] T011 Separate the nib generation checkpoint watermark from the local
      checkpoint record ordinal (or seed the new task's checkpoint state
      consistently) so checkpoints mirrored by a resumed generation can be
      restored by later resumes/replacements. (`internal/worker/runner`,
      `internal/checkpoint`)
- [ ] T012 Add runner tests proving the MCP-originated guidance source derived by
      the trusted server is preserved as MCP provenance in the worker bootstrap
      prompt. (`internal/worker/runner`)
- [ ] T013 Add runner tests proving prior node board conversation and timeline
      watermark are carried into the resumed worker's bootstrap (preserving
      interjection identity and provenance). (`internal/worker/runner`,
      `internal/server`)
- [ ] T014 Add runner tests proving `reset_qc_rounds=false` initializes the
      resumed worker with the consumed QC round count from the resumed state
      (observable remaining rounds), while `reset_qc_rounds=true` grants the full
      budget. (`internal/worker/runner`)

## Phase 3 — End-to-End Coverage & Polish

- [ ] T015 Add the real backend end-to-end regression through `RunActor`, the
      real nib task bridge/checkpoint path, and the worker executor with a real
      workspace checkout: assert checkout from the resumed checkpoint, a renewed
      QC round, first-turn guidance delivery, and downstream advancement on real
      completion. (`internal/actor/run`, `internal/worker/runner`)
- [ ] T016 Fix fixed-position/overlay styling for the teleported resume dialog in
      `NodeInlinePanel.vue` and update component tests. (`web`)
- [ ] T017 Update `summary.md` architecture/verification claims to match actual
      persistence and test behavior. (`/.sofa/artifacts/summary.md`)

## Verification

- [ ] T018 `gofmt` changed Go files; `go build ./...`; `go vet ./...`.
- [ ] T019 `go test -count=1 ./internal/worker/runner ./internal/actor/run ./internal/server ./internal/mcpserver ./internal/cli`
      plus `-race` on the changed packages.
- [ ] T020 `go run ./cmd/nibboundary ./nib/...` and frontend tests/typecheck.
