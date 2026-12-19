# Implementation Plan — Issue #107

## Approach

1. Add an explicit `streamingTextKeys` allowlist in `nib/worker/events.go` for true
   streaming text/output JSON fields (`text`, `delta`, `content`, `output`, `stdout`,
   `stderr`, `message`, `chunk`, `reasoning`, `thinking`).
2. Classify each JSON string leaf from its owning field key (nearest non-index path
   element), not the outermost ancestor: discrete leaves under allowlisted containers stay
   stateless, streaming leaves under neutral envelopes still stream, and scalar elements of
   streaming arrays stream through their array key (or a top-level JSON string). Raw text
   payloads continue to use the streaming scrubber directly.
3. Treat known finite subtrees (`arguments`, `result`) and complete harness snapshot events
   (`harness.assistant_message`, `harness.assistant_reasoning`) as stateless; keep their
   real delta event kinds streaming.
4. Scrub non-streaming JSON string leaves with stateless `ScrubStrict` and never create a
   `StreamScrubber` record for them, so `Finalize()` cannot emit synthetic metadata tails.
5. Keep original keys in path elements for classification/stream identity and scrubbed keys
   for emitted JSON and tail reconstruction.
6. Reconstruct finalized JSON tail paths from original path keys using the current task
   `ScrubStrict` for every non-index key (including ancestors), preserving array indices;
   also refresh the stored path on every matching stream lookup without replacing or
   splitting the existing `StreamScrubber`.
7. Add red-first regression tests in `nib/worker/issue107_regression_test.go` covering the
   live failure shape, split-secret streaming text redaction, stateless embedded secret
   scrubbing, the QC Round 1 nested/envelope/redacted-key/finite-snapshot matrix, and the
   QC Round 2 key-registration tail cases through production `newTaskRuntime` wiring.

## Old-Path Parity Table

| Old path / caller / field | New destination |
| --- | --- |
| `scrubbingEventSink.scrubJSONString` unconditionally creating a `StreamScrubber` for every JSON string field | Leaf-path classification via `isStreamingTextField`; true streaming leaves use `StreamScrubber`, all other strings use stateless `ScrubStrict` |
| `scrubbingEventSink.scrubJSONMap` path using already-scrubbed key for classification and stream identity | `pathElement{key, emittedKey}`: classify and key streams by original key, emit/tail-reconstruct with scrubbed key |
| `scrubbingEventSink.scrubJSONMap` value path for `kind` / `tool_name` / `event_id` / `tool_call_id` / `session_id` / `session_role` / `model`, including nested leaves under `output` / `content` | Stateless `ScrubStrict` from leaf key (no cross-event holdback, no stream record) |
| Neutral-envelope streaming leaves (`data.delta`, `parts[].stdout`) and scalar streaming arrays (`output:["..."]`) | Streaming from nearest leaf key via `isStreamingTextField` |
| Known finite subtrees (`arguments`, `result`) and complete `harness.assistant_message` / `harness.assistant_reasoning` snapshots | Stateless `ScrubStrict`; delta kinds (`*_delta`, `tool_shell_output`) remain streaming |
| `scrubbingEventSink.scrubJSONTextPayload` top-level JSON string payload | Unchanged streaming `payloadJSONString` path |
| `scrubbingEventSink.scrubRawText` invalid/raw payload | Unchanged streaming `payloadRawText` path |
| `scrubbingEventSink.scrubFiniteJSONPayload` (`sofa.worker.outcome` succeeded) | Unchanged stateless finite JSON scrubbing |
| `scrubbingEventSink.Finalize` / `finishStreams` flushing all recorded streams | Unchanged; only true streaming text streams are recorded now, so metadata streams produce no synthetic tail events |
| `encodeTailPayload(record, tail)` using the `record.path` emitted keys captured when the stream was created | `s.encodeTailPayload` uses `s.currentTailPath` to recompute each non-index original key with current `ScrubStrict` at finalize; `stream` also refreshes `record.path` on cache hits without replacing the pending scrubber |
| Existing split-secret streaming tests using `message` / `chunk` keys | Preserved via allowlist (`message`, `chunk`) |

## Verification

Targeted `TestIssue107*` tests, full `./nib/worker/...` tests, race tests on changed
package, `golangci-lint run ./nib/worker/...`, and `go run ./cmd/nibboundary ./nib/...`.
