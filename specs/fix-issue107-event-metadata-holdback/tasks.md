# Tasks — Issue #107

- [x] T001 Add red-first regression test preserving discrete harness metadata fields (`kind`, `tool_name`, `event_id`, `tool_call_id`, `session_id`, `session_role`, `model`) verbatim across consecutive events with short holdback-triggering secrets.
- [x] T002 Add regression test proving split secrets in streaming `text` fields are still redacted across consecutive emits and flushed on `Finalize()`.
- [x] T003 Add regression test proving secrets embedded in discrete metadata fields are still statelessly scrubbed without creating streaming tail events.
- [x] T004 Add `streamingTextKeys` allowlist and `isStreamingTextField` classification in `nib/worker/events.go`.
- [x] T005 Scrub non-streaming JSON string fields statelessly with `ScrubStrict` and ensure `Finalize()` only flushes true streaming streams.
- [x] T006 Run `go test ./nib/worker/... -count=1`, targeted race tests, `golangci-lint run ./nib/worker/...`, and `go run ./cmd/nibboundary ./nib/...`.
- [x] T007 Write `/.sofa/artifacts/summary.md` with `## Production Wiring` and `## Rerun & Compat Tests`.
- [x] T008 Add QC Round 1 red-first frozen matrix (`TestIssue107QCRound1FrozenMatrix`) through production `newTaskRuntime` for nested metadata under output/content, streaming under neutral envelopes/arrays, redacted-key streaming, finite harness snapshots, and delta-kind streaming.
- [x] T009 Replace outermost-key classification with leaf-path classification using original keys, finite subtree/snapshot detection, and scrubbed emitted/tail keys.
- [x] T010 Re-run `go test ./nib/worker/... -count=1`, `go test -race -count=1 ./nib/worker`, `golangci-lint run ./nib/worker/...`, and `go run ./cmd/nibboundary ./nib/...`; update summary line references.
- [x] T011 Add red-first `TestIssue107TailAfterKeyRegistration` through production `newTaskRuntime` covering leaf and nested tail keys after secret registration, plus continuity after key registration, asserting both sinks after each emit and two finalizations.
- [x] T012 Reconstruct finalized JSON tail paths from original keys with current task `ScrubStrict` (preserving indices) and refresh stream tail paths on lookup without replacing the pending `StreamScrubber`.
- [x] T013 Re-run `go test ./nib/worker/... -count=1`, `go test -race -count=1 ./nib/worker`, `golangci-lint run ./nib/worker/...`, and `go run ./cmd/nibboundary ./nib/...`; update summary line references.
