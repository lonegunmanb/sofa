# Tasks: 213c

- [x] T001 Write failing tests in `internal/actor/run/nib_terminal_ack_test.go` for three-step
  ACK ordering, 7-day `RESULT_UNKNOWN` vs `ReauthorizeSubmit`, rework `Gen+1`, and Diverge
  candidate isolation.
- [x] T002 Add terminal adoption orchestration and 7-day arbitration in
  `internal/actor/run/nib_terminal_ack.go`.
- [x] T003 Wire terminal adoption, persisted `IssuedAt`, rework generation bump, and recovery
  classification into `internal/actor/run/run_actor.go`.
- [x] T004 Adapt Diverge multi-candidate `OwnerRef.SubID` submission and promotion in
  `internal/actor/run/work_promotion.go`.
- [x] T005 Run targeted tests and `go run ./scripts/check-go-quality.go`; fix all failures.
- [x] T006 Write `/.sofa/artifacts/summary.md` and tick all tasks.
- [x] T007 Add `TestRunActor_DivergeRuntimeSubmitsAdoptsAndPromotesBestCandidate` proving the
  production RunActor path submits isolated candidate tasks, adopts/ACKs independent terminal
  receipts, and promotes the winning commit through the shared work-ref promotion state machine.
- [x] T008 Extract production `newControlPlaneRunActorOptions` wiring and add
  `TestControlPlaneRunActorWiringPinsPersistsThenAcksArtifacts` proving the wired file-backed
  artifact pinner persists a pin and the adopted terminal state strictly before ACK.
