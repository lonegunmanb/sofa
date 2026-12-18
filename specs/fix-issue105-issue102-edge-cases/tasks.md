# Tasks — Issue #105

- [ ] T001 Add QC-020 regression tests for successful `result_json` schema preservation through the final event sink under JSON-token-colliding short secrets.
- [ ] T002 Add QC-021 regression tests for oversized strict stream secrets spanning chunk boundaries.
- [ ] T003 Add QC-022 regression tests for short inline credentials in checkpoint diary inputs and JSON checkpoint payloads.
- [ ] T004 Add QC-023 regression test for missing module-qualified provider lookup failing closed.
- [ ] T005 Add QC-024 regression tests for non-strict adapter base strict scrubbing and diagnostic/event payloads.
- [ ] T006 Implement QC-021 stream holdback hardening in `nib/redact/redactor.go`.
- [ ] T007 Implement QC-020 final sink successful schema preservation in `nib/worker/events.go`.
- [ ] T008 Implement QC-022 diary/JSON strict scrubbing in redactor merge, runner diary paths, and secrets JSON scrubber.
- [ ] T009 Implement QC-023 fail-closed qualified provider lookup.
- [ ] T010 Implement QC-024 adapter-base strict scrubbing and strict diagnostic/event scrubbing.
- [ ] T011 Run targeted tests, race tests, golangci-lint, and nibboundary; write summary artifact.
