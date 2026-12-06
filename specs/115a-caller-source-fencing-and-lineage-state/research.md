# Research: Slice 115a

## R1 — Why the fence lives in prompt assembly and never in persisted `Text`

Two consumers read the same board conversation:

1. the **sandboxed LLM**, which must be able to tell automated MCP guidance apart from operator
   authority (`docs/stage8/mcp-and-sep3415-events-design.md` §2.3);
2. the **Web UI / `GET /messages`**, which must show exactly what the author typed.

If the fence were written into `ConversationEntry.Text` at ingress, every API consumer and hook
(`localNodeControlPlane`, dashboard fixtures, `uidemo`) would need to strip it again, and a legacy
client that re-posts the text would smuggle XML into the next message. Instead the fence is produced
at the three and only three prompt-assembly seams:

- `GateController.PreToolUse` → `formatInterjectionsContext` (mid-turn drain),
- `driveTurnLoop` → `mergePreTurnInterjections` (first-turn merge),
- `formatDecisionInterjection` / `formatMultiQuestionInterjection` (decision answers, sub-slice 2).

`FormatInterjectionForLLM` is exported from `internal/session` so all seams share one string, which
is what the C2 contract asserts. `NodeActor` deliberately keeps the raw text.

## R2 — Zero-value `CallerSource{}` backward compatibility

Historical persisted state (`ConversationEntry`, `HumanInterjection`, `DecisionCard`, `RunSummary`)
has no `source` key. Go's `encoding/json` leaves the field at its zero value, whose `Kind` is `""`.
`EffectiveKind()` maps everything except `CallerKindMCP` to `CallerKindHuman`, so:

- persisted human messages keep their exact previous rendering (`[Human Interjection]`,
  `## Latest Human Board Messages`, `### Human Message`);
- no migration or state version bump is required;
- `Normalize()` never stores `Kind: ""`: it materializes `human` or `mcp`, so newly written records
  are self-describing while old ones stay implicitly human.

## R3 — JSON round-trip of `Source,omitempty`

`CallerSource` is a struct, not a pointer. `omitempty` on a struct field in `encoding/json` only
omits the field when it is the zero value of its type, and structs are never "empty" for
`encoding/json` (only `false`, `0`, `nil`, `""` and zero-length slices/maps). So
`Source CallerSource `json:"source,omitempty"`` is always emitted as `"source":{}`.

We keep `omitempty` inside `CallerSource` on `Kind` and `ClientName` (strings, correctly omitted),
which yields `"source":{}` for a zero value. That is unambiguous:

- decoding `"source":{}` yields the zero value, which `EffectiveKind()` reads as human;
- the extra empty object is a few bytes and never affects behaviour;
- avoiding `*CallerSource` keeps every call site nil-safe and keeps `Normalize()` a value method.

The round-trip test asserts the decoded value equals `CallerSource{Kind: CallerKindHuman}` after
`Normalize()` rather than asserting key absence.

## R4 — Why `RunActor`, not `NodeActor`, owns merge-host trap cards

`trap_human` cards live in two places. Node-scoped traps are owned by `NodeActor` and answered by
the node decision handler. The merge-host trap is owned by `MergeActor`/`RunActor` state because it
blocks the whole Run, not one node, and is answered through `RunActor.SubmitTrapDecision`. Adding
the method to `RunClient` (slice 115a-3) is what lets `internal/server` later answer a merge trap
card through the same seam as every other Run operation without reaching into `MergeActor`.

The `Source` field on `SubmitTrapDecisionReq` is therefore recorded on the Run-scoped card, which is
what the dashboard shows when a merge trap is waiting.

## R5 — Lineage inheritance rule in `OperatorActor.UpsertRun`

`OperatorActor.UpsertRun` is fed by repeated state syncs. The sync source (control-plane projection)
does not always carry MCP lineage — a later heartbeat may serialize a reduced summary. Losing
`CreatedBy`/`MCPLineageDepth` on such a sync would silently reset the runaway-fuse counter and
break `docs/stage8/README.md` contract #6.

The rule therefore mirrors the already-proven `PlanSHA256` retention:

```go
if req.CreatedBy == (session.CallerSource{}) && existing.CreatedBy != (session.CallerSource{}) {
    merged.CreatedBy = existing.CreatedBy
}
if req.MCPLineageDepth == 0 && existing.MCPLineageDepth != 0 {
    merged.MCPLineageDepth = existing.MCPLineageDepth
}
```

`summaryFromState` must additionally read both fields straight off `persistedRunState` (not off a
derived projection), so a `GetRunState` after restart still returns depth `2` for a fork of a fork.

Human-created Runs persist `CreatedBy.Kind == human` (or zero) and `MCPLineageDepth == 0`; MCP
upload-ticket Runs persist depth `1`; MCP `fork`/`diverge` persist `parent + 1` (slice `117`).

## R6 — Why `mergePendingInterjections` must carry `Source`

`mergePendingInterjections` resurrects messages that were drained from the FIFO but never persisted
to the timeline (worker crash / restart before the board write). If it dropped `Source`, an MCP
guidance message would be resurrected as human text, defeating US1 for exactly the recovery path
that matters most. Copying `Source.Normalize()` keeps the record self-describing and re-fencing works
on the next prompt assembly.
