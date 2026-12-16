# Tasks — Slice 224

- [x] T001 Inspect existing checkpoint attribute flow across worker spec, planner, applyeval, and diverge; record spec/plan.
- [x] T002 Add failing worker schema tests for defaults, null, validation, QC attributes, and JSON round-trip.
- [x] T003 Add failing `EffectiveQCSettings` tests for homogeneous inheritance and heterogeneous model isolation.
- [x] T004 Add failing applyeval tests for plan-archive round-trip, deferred dynamic workers, and validation.
- [x] T005 Add failing diverge tests for override validation and positive-only dynamic shard export.
- [x] T006 Implement worker/QC schema fields, decode validation, and session-setting inheritance.
- [x] T007 Align planner export for worker and QC new attributes.
- [x] T008 Align applyeval plan/deferred worker and QC decoding/validation.
- [x] T009 Align diverge export rendering and `self` snapshot exposure.
- [x] T010 Run targeted tests, `go run ./scripts/check-go-quality.go`, tick tasks, and write `/.sofa/artifacts/summary.md`.
