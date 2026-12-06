# Data model: Slice 121

## CLI errors

```go
// internal/cli/command.go
const ExitTimeout = 124

type timeoutError struct{ err error }

func (e *timeoutError) Error() string { return e.err.Error() }
func (e *timeoutError) Unwrap() error { return e.err }
```

`ExitCode`: `nil` → `0`; `*usageError` → `2`; `*timeoutError` → `124`; otherwise `1`.
`Run` keeps its existing cancelled-context check that returns `130` before `ExitCode`.

## SEP-3415 wire types (CLI-local, `internal/cli/events_cmd.go`)

```go
type eventRPCRequest struct {
    JSONRPC string `json:"jsonrpc"`
    ID      int64  `json:"id"`
    Method  string `json:"method"`
    Params  any    `json:"params"`
}

type eventRPCResponse struct {
    JSONRPC string          `json:"jsonrpc"`
    ID      json.RawMessage `json:"id"`
    Result  json.RawMessage `json:"result"`
    Error   *eventRPCError  `json:"error"`
}

type eventRPCError struct {
    Code    int    `json:"code"`
    Message string `json:"message"`
}

type pollResult struct {
    ResultType string            `json:"resultType"`
    Events     []eventOccurrence `json:"events"`
    Cursor     string            `json:"cursor"`
    Truncated  bool              `json:"truncated"`
    HasMore    bool              `json:"hasMore"`
    NextPollMs int               `json:"nextPollMs"`
}

type eventOccurrence struct {
    EventID   string          `json:"eventId"`
    Name      string          `json:"name"`
    Timestamp time.Time       `json:"timestamp"`
    Cursor    string          `json:"cursor"`
    Data      json.RawMessage `json:"data"`
}
```

SSE frames use the same `eventOccurrence` fields under `params`, plus `notifications/events/active`
and `notifications/events/heartbeat` frames carrying only `cursor` / `truncated`.

## Run snapshot

`server.RunDetailResponse` (existing) is decoded verbatim. The fields this slice reads:

| Field | Use |
| :--- | :--- |
| `run_id` | identity in the emitted JSON |
| `status` | terminal detection (`SUCCEEDED`, `FAILED`, `DELETED`) |
| `error_message` | the single `stderr` error for `FAILED` |
| `outputs` | `--output outputs` payload |

A mid-wait `404` synthesizes `{run_id, status: "DELETED"}`; `outputs` becomes `{}`.

## Emitted NDJSON line (`sofa events watch`)

```json
{"eventId":"evt_run_r1_3","name":"sofa.run.state_changed","timestamp":"2026-12-06T15:44:18Z","cursor":"v1:abc:3","data":{"run_id":"r1","status":"FAILED"}}
```

Every line is produced by `json.Marshal` of the same struct and terminated by `\n`; no other text is
ever written to `stdout`.

## Exit contract

| Situation | stdout | exit |
| :--- | :--- | :--- |
| `SUCCEEDED` | one JSON line | `0` |
| `FAILED` | one JSON line | `1` |
| deleted mid-wait | `{"run_id","status":"DELETED"}` or `{}` | `1` |
| unknown run at startup | empty | `1` |
| bad flag / unknown `--event` | empty | `2` |
| `--timeout` elapsed | per above (none unless settled) | `124` |
| `SIGINT` | per above | `130` |
