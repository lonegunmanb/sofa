# Tasks — Issue #57 Slice 2e

- [x] T001 Add shared `RecoverReq`/`RecoverResp` DTOs and `ClientStub.Recover` in `internal/actor/merge`.
- [x] T002 Add failing `TestIssue57S21SingleSlotReworkConvergesAfterFaults` with a drop-wake relay and a failing reminder registration.
- [x] T003 Add failing `TestIssue57S29ColdTornSnapshotRecovers` for settled and cancelled torn envelopes.
- [x] T004 Add failing Run-level `RecoverActiveRuns` wiring test for non-terminal merge tracks.
- [x] T005 Add domain `NoticeFor` reconstruction for terminal history rows.
- [x] T006 Implement idempotent `gen/merge.(*MergeActor).Recover` with control rebuild, release obligations, missing outbox repair, and reminder re-arming.
- [x] T007 Extend `run.MergeController`, `daprMergeController`, and the test fake with `Recover`.
- [x] T008 Collect non-terminal merge-track recovery actions during reconcile and execute them outside the Run actor lock.
- [x] T009 Verify S2-1/S2-9 tests pass, hookspurity passes, specgen check passes, and `check-go-quality.go` passes.
