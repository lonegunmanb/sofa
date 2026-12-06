# Contracts: Caller Source & Prompt Fencing (Slice 115a)

## C1 — Session type contract (`internal/session/diary.go`)

```go
type CallerKind string
const (
    CallerKindHuman CallerKind = "human"
    CallerKindMCP   CallerKind = "mcp"
)

type CallerSource struct {
    Kind       CallerKind `json:"kind,omitempty"`
    ClientName string     `json:"client_name,omitempty"`
}

func (s CallerSource) EffectiveKind() CallerKind   // "" | "human" | anything-but-mcp ⇒ CallerKindHuman
func (s CallerSource) Normalize() CallerSource     // MCP ⇒ {mcp, sanitized}; else {human}
func SanitizeClientName(raw string) string         // [A-Za-z0-9._-], ≤64 bytes, "" ⇒ "unknown"
func FormatInterjectionForLLM(item HumanInterjection) string
```

Guarantees:

1. `CallerSource{}.EffectiveKind() == CallerKindHuman`.
2. `CallerSource{Kind: "human", ClientName: "x"}.Normalize() == CallerSource{Kind: CallerKindHuman}`.
3. `SanitizeClientName` is idempotent for any already-sanitized input.
4. `len(SanitizeClientName(anything)) <= 64` always holds when the result is not `unknown`.

## C2 — Exact prompt-fence strings

| Constant | Value |
|----------|-------|
| guidance open | `<mcp_agent_guidance client="%s">` where `%s = SanitizeClientName(item.Source.ClientName)` |
| guidance body | `\n` + `strings.TrimSpace(item.Message)` + `\n` |
| guidance close | `</mcp_agent_guidance>` |
| decision open | `<mcp_agent_decision_response card_id="%s" client="%s">` |
| decision close | `</mcp_agent_decision_response>` |
| human body | `strings.TrimSpace(item.Message)` — no wrapper |

Full interjection block produced by `FormatInterjectionForLLM`:

```
<mcp_agent_guidance client="cursor">
please rotate keys
</mcp_agent_guidance>
```

Header strings:

| Batch contains MCP | `formatInterjectionsContext` header | `mergePreTurnInterjections` header |
|--------------------|-------------------------------------|-------------------------------------|
| no | `[Human Interjection]` (byte-for-byte today) | `## Latest Human Board Messages` |
| yes | `[Board Interjection]` | `## Latest Board Messages` |

Per-item rendering in both seams:

```
\n- (<id>) <FormatInterjectionForLLM(item)>
```

followed, when `WaitForConfirmation`, by
` [WAIT_FOR_CONFIRMATION: answer the human and call sofa_pause_for_human]`.

## C3 — Node decision-gate contract (sub-slice 2)

| Condition | Result |
|-----------|--------|
| `Status == StatusWaitingHuman` + pending `DecisionCard` + `Source.EffectiveKind() == mcp` | `errors.Is(err, ErrInvalidState)`; card untouched |
| same state + human source | existing auto-answer behaviour |
| MCP message, no pending card | accepted; `PendingUnrepliedHumanCount++`; raw text persisted |
| decision answer, MCP source | `formatDecisionInterjection` / `formatMultiQuestionInterjection` wrap in `<mcp_agent_decision_response …>` |
| `buildDecisionSnapshotLocked` | includes only `Source.EffectiveKind() == CallerKindHuman` entries |

## C4 — Run lineage contract (sub-slice 3)

| Field | Persisted | `summaryFromState` | `UpsertRun` reconciliation |
|-------|-----------|--------------------|----------------------------|
| `CreatedBy` | yes | copied from `persistedRunState` | zero incoming + non-zero existing ⇒ keep existing |
| `MCPLineageDepth` | yes | copied from `persistedRunState` | `0` incoming + non-zero existing ⇒ keep existing |

Depth semantics: human `0`, MCP upload `1`, MCP fork/diverge `parent + 1`.

## C5 — `RunClient` contract (sub-slice 3)

```go
type RunClient interface {
    // …existing methods…
    SubmitTrapDecision(ctx context.Context, req *SubmitTrapDecisionReq) (*SubmitTrapDecisionResp, error)
}

type SubmitTrapDecisionReq struct {
    // …existing fields…
    Source session.CallerSource `json:"source,omitempty"`
}
```

Implemented identically by `RunClientStub`, `directRunClient` and `daprRunClient`.

## C6 — Non-goals

- No XML in persisted `ConversationEntry.Text` / `HumanInterjection.Message`.
- No HTML/XML escaping of message bodies (the fence is a provenance marker, not an HTML sink).
- No new authentication, no MCP transport, no `internal/mcpserver` import.
- No change to `go.mod` / `go.sum`.
- No change to `internal/server`, `internal/cli` or `web/` in this batch.
- No dependency on the suspended `082`–`093` IM gateway.
