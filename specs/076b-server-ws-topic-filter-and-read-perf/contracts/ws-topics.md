# Contract: WebSocket topic filter (`GET /api/v1/ws?topics=...`)

## 1. Grammar

```
topics := topic ("," topic)*
topic  := 1*( VCHAR ) ; surrounding ASCII whitespace is trimmed
```

- The raw value is read with `r.URL.Query().Get("topics")`.
- Split on `,`; `TrimSpace` each element; drop empty elements.
- If the resulting set is empty (absent, `""`, or only commas/whitespace), the client subscribes to
  **all** topics (backward compatible).
- Duplicates collapse into one set member.

Examples:

| Input | Resulting set |
|---|---|
| `<absent>` | `nil` (all topics) |
| `""` | `nil` (all topics) |
| `" sofa.run.events , ,sofa-events "` | `{"sofa.run.events", "sofa-events"}` |

## 2. Filtering

A client with a non-empty topic set receives a frame only when `ev.Topic` is a member. A client
with a nil/empty set receives every frame it is otherwise eligible for.

`run_id` filtering, subprotocol authentication (`sofa.v1` + `sofa.bearer.<base64url(token)>`), and
origin anti-CSRF behaviour are unchanged and compose with topic filtering (both must pass).

## 3. Buffer and backpressure

- Per-client buffer: `defaultWSClientBuffer = 512` frames.
- Delivery is non-blocking. When a client's channel is full:
  - **Drop silently** when `ev.Topic == "sofa-events"` and (`strings.HasSuffix(ev.Type, "_delta")`
    or `ev.Type == "tool_shell_output"`). The client is **not** cancelled; the connection stays open.
  - **Cancel** otherwise (existing strict-backpressure rule for critical state/log frames).
- Slow clients are collected while holding the hub read lock and cancelled after releasing it.

## 4. Observable guarantees

1. A `sofa.run.events`-only subscriber draining slowly is never disconnected by a 1000-frame
   `assistant_message_delta` burst, and receives zero `sofa-events` frames.
2. An unfiltered subscriber survives a buffer-filling delta burst but is cancelled by an overflow
   caused by a critical frame.
3. Topic parsing never panics or errors; malformed input degrades to either a trimmed set or "all
   topics".
