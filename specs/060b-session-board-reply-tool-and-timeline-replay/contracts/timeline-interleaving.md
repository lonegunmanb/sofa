# Contract: `FormatInterleavedTimeline`

```go
func FormatInterleavedTimeline(checkpoints []TimelineCheckpoint, entries []ConversationEntry, restoredCheckpointSeq uint64) string
```

## Inputs

- `checkpoints`: historical checkpoint projections (may be empty or contain legacy
  `TimelineSeq == 0` records).
- `entries`: board conversation entries (`Archived == true` are ignored).
- `restoredCheckpointSeq`: when `> 0`, the checkpoint whose block is followed by the watermark.

## Ordering

1. Legacy checkpoints (`TimelineSeq == 0`) first, ascending by `Seq`.
2. Remaining items ascending by `TimelineSeq` (stable for equal sequences).
3. Nil / empty inputs render `""`; the function never panics.

## Rendering

- Checkpoint block: heading identifying `Checkpoint #<Seq>`, epoch, and `FinalSHA`, then the
  diary sections (Completed / Decisions / Hypotheses / Test Evidence / Open Questions /
  Next Steps), omitting empty sections.
- `human_message` → `### Human Message`, body text.
- `agent_reply` → `### Agent Reply`, body text.
- `decision_request` → `### [Agent Question]`, followed by question, context, options, and the
  recommendation.
- `decision_response` → `### [Human Decision Reply]`, followed by the selected option and any
  free-form answer text.
- `rerun_divider` → `### Rerun Divider`, body text.
- Immediately after the checkpoint with `Seq == restoredCheckpointSeq` (when
  `restoredCheckpointSeq > 0`) insert exactly:
  `--- [Restored Workspace HEAD: Checkpoint #<seq> (<sha>) — uncommitted file edits after this point were rolled back on recovery, but all board messages below are authoritative and remain in effect] ---`

## Determinism

Same inputs always produce byte-identical output. No map iteration, no timestamps, no
environment access.
