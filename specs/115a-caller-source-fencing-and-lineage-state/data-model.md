# Data Model: Slice 115a

## `CallerKind`

```go
type CallerKind string

const (
    CallerKindHuman CallerKind = "human"
    CallerKindMCP   CallerKind = "mcp"
)
```

## `CallerSource`

```go
type CallerSource struct {
    Kind       CallerKind `json:"kind,omitempty"`
    ClientName string     `json:"client_name,omitempty"`
}
```

| Method | Rule |
|--------|------|
| `EffectiveKind()` | `mcp` **iff** `Kind == CallerKindMCP`; every other value (including `""`) is `human` |
| `Normalize()` | MCP → `{mcp, SanitizeClientName(ClientName)}`; otherwise → `{human}` (client name dropped) |

### Canonical JSON

| Value | Wire form |
|-------|-----------|
| zero value | `"source":{}` |
| human after normalize | `"source":{"kind":"human"}` |
| MCP after normalize | `"source":{"kind":"mcp","client_name":"cursor"}` |

Historical records with no `source` key decode to the zero value and behave exactly as human.

## `SanitizeClientName(raw string) string`

| Step | Rule |
|------|------|
| 1 | Trim leading/trailing whitespace |
| 2 | Scan **bytes**; keep only `A..Z`, `a..z`, `0..9`, `.`, `-`, `_` |
| 3 | Stop after 64 kept bytes (truncation is byte-exact; non-ASCII is dropped first, so no partial UTF-8 can survive) |
| 4 | Empty result → `"unknown"` |

| Input | Output |
|-------|--------|
| `evil"><script>` | `evilscript` |
| `   ` | `unknown` |
| `strings.Repeat("a", 80)` | 64 × `a` |
| `café` | `caf` |
| `cursor-ide` | `cursor-ide` |

## `ConversationEntry.Source`

```go
type ConversationEntry struct {
    // …existing fields…
    Source CallerSource `json:"source,omitempty"`
}
```

Invariants:

- `Text` is always raw sanitized plain text — never contains `<mcp_agent_guidance`.
- `Source` is persisted as supplied by `NodeActor` after `Normalize()`.
- `writeConversationEntry` uses `Source` only for the heading:

| Kind | Human heading | MCP heading |
|------|---------------|-------------|
| `human_message` | `### Human Message` | `### [MCP: cursor]` |
| `decision_response` | `### [Human Decision Reply]` | `### [MCP: cursor Decision Reply]` |
| other | unchanged | unchanged |

## `HumanInterjection.Source`

```go
type HumanInterjection struct {
    ID                  string       `json:"id"`
    Message             string       `json:"message"`
    WaitForConfirmation bool         `json:"wait_for_confirmation"`
    Source              CallerSource `json:"source,omitempty"`
}
```

`Message` stays raw. `FormatInterjectionForLLM` is the only producer of the fence.

## `DecisionCard.Source` (sub-slice 2)

```go
type DecisionCard struct {
    // …existing fields…
    Source CallerSource `json:"source,omitempty"`
}
```

## `RunSummary.CreatedBy` / `RunSummary.MCPLineageDepth` (sub-slice 3)

```go
type RunSummary struct {
    // …existing fields…
    CreatedBy       session.CallerSource `json:"created_by,omitempty"`
    MCPLineageDepth uint32               `json:"mcp_lineage_depth,omitempty"`
}
```

| Origin | `CreatedBy.Kind` | `MCPLineageDepth` |
|--------|------------------|-------------------|
| CLI / Web UI | `human` | `0` |
| MCP upload ticket (`115b`) | `mcp` | `1` |
| MCP `fork` / `diverge` (`117`) | inherited client | `parent + 1` |

## Persistence / state-sync matrix

| Field | `persistedRunState` | `summaryFromState` | `OperatorActor.UpsertRun` |
|-------|--------------------|--------------------|---------------------------|
| `CreatedBy` | stored verbatim | read from state | keep `existing` when incoming is zero |
| `MCPLineageDepth` | stored verbatim | read from state | keep `existing` when incoming is `0` |
| `PlanSHA256` | stored verbatim | read from state | keep `existing` when incoming is empty (pre-existing rule) |

## Fence grammar

```
<mcp_agent_guidance client="<sanitized>">\n<trimmed message>\n</mcp_agent_guidance>
<mcp_agent_decision_response card_id="<card id>" client="<sanitized>">\n<answer>\n</mcp_agent_decision_response>
```

- `client` is always produced through `SanitizeClientName`, so it matches `^[A-Za-z0-9._-]{1,64}$`.
- Messages are `strings.TrimSpace`-ed before wrapping; a trailing newline before `</…>` is the only
  permitted formatting.
- Human sources never receive a fence.
