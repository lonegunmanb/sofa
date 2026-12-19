# Issue #107 — Stop applying cross-event StreamScrubber holdback to discrete metadata/enum JSON fields

## Summary

`nib/worker/events.go` created a stateful cross-event `StreamScrubber` for every JSON
string field emitted through `scrubbingEventSink`, including discrete enum/metadata/
identifier fields such as `kind`, `tool_name`, `event_id`, `tool_call_id`, `session_id`,
`session_role`, and `model`. Short accepted secrets caused trailing-byte holdback on
clean values, rotating enum values across consecutive events (`"bash"` -> `"hbas"`,
`"kind":"assistant_tool_call_delta"` -> `"aassistant_tool_call_delt"`), which broke Web UI
delta coalescing in `LogTable`.

## Scope

Only `nib/worker/**` and `specs/fix-issue107-event-metadata-holdback/**`.

## Acceptance Criteria

1. Cross-event stateful `StreamScrubber` holdback is applied only to true streaming string
   leaves: leaves whose owning field key (nearest non-index path element) is in the
   `streamingTextKeys` allowlist (`text`, `delta`, `content`, `output`, `stdout`, `stderr`,
   `message`, `chunk`, `reasoning`, `thinking`), scalar elements of streaming arrays, and
   raw/top-level text payloads (`payloadRawText`, `payloadJSONString`).
2. Metadata/enum/identifier leaves nested inside an allowlisted container (for example
   `output.tool_name` or `content[].type`) are classified from their own leaf key and
   scrubbed statelessly with `ScrubStrict`, while streaming fields beneath neutral
   envelopes (`data.delta`, `parts[].stdout`) still stream.
3. Known finite subtrees (`arguments`, `result`) and complete harness snapshot events
   (`harness.assistant_message`, `harness.assistant_reasoning`) are scrubbed statelessly
   with `ScrubStrict`; their real delta events remain streaming.
4. Classification uses original (unscrubbed) JSON field keys, while emitted keys and
   reconstructed tail paths remain scrubbed and stream identities stay independent per
   original field path.
5. `Finalize()` only flushes true streaming text streams and never emits synthetic tail
   events for metadata or finite snapshot fields.
6. Split secrets in consecutive streaming text events are still redacted before forwarding
   and flushed on `Finalize()`.
7. Finalized JSON stream tails reconstruct every path key from its original key using the
   current task secrets (`ScrubStrict`), including ancestor objects while preserving array
   indices, so secrets registered after a stream is created or between emits are never
   emitted in plaintext tail keys. Stream identity and the pending `StreamScrubber` remain
   unchanged across key redaction updates.
8. All existing `nib/worker` tests remain green and adversarial Issue #107 regression tests
   reproduce and pin the live failure shape, all QC Round 1 matrix rows, and QC Round 2
   key-registration tail cases.
