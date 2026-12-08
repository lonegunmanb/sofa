# Quickstart: Slice 134 — Tool stdio Live Redacted Log Streaming

## 1. What a workflow author sees

Nothing changes in HCL. A custom tool that prints to `stdout`/`stderr` now appears in the dashboard's
`LogTable` **while it runs**, redacted, and the same lines land in the archived JSONL.

```go
func main() {
    fmt.Println("cloning repository...")            // appears immediately
    fmt.Fprintf(os.Stderr, "warning: shallow clone") // appears immediately, stderr
    // structured result on the out-of-band channel (slice 133)
    writeResult(os.Getenv("SOFA_TOOL_RESULT_PATH"), payload)
}
```

## 2. What a security reviewer should verify

1. A secret is never visible in the stream, **even when it straddles two `Write` calls**:

   ```go
   fmt.Print(jwt[:len(jwt)/2])   // first half only — no flush yet
   fmt.Print(jwt[len(jwt)/2:])   // second half
   ```
   The dashboard shows one `[REDACTED]`, never a half-secret.

2. Node-level `sensitive = true` variables are redacted too, because the executor merges the node
   `Redactor` with the per-call `env_refs` secrets via `Redactor.Merge`.

3. The archive JSONL (`nodeLogPipeline`) contains the same redacted text as the live stream — there is
   no plaintext path.

## 3. What an operator should verify

| Scenario | Expected |
|---|---|
| a tool printing one line per second | new line per second in `LogTable`, never declared stalled |
| a tool that prints nothing for 5 minutes | watchdog still detects the stall (no fake keepalive) |
| `yes ""` | `2048` events then `[tool stdio stream truncated]`, worker stays responsive |
| a 10 MiB single-line dump | `2 MiB` cap then the truncation notice |
| QC custom tool | identical live output, stamped with the QC `SessionRole`/`Round` |

## 4. Running the tests

```bash
# Tier 1 — redaction kernel, streamer, budget, engine streaming, session emission
go test ./internal/redact/ ./internal/sandbox/runtime/ ./internal/tool/runtime/ \
        ./internal/session/ -count=1

# The three slice-134 acceptance tests
go test ./internal/session/ -run "TestGateControllerEmitToolOutput|TestRunWorkPhaseStreams|TestRunQCPhaseStreams" -count=1 -v

# Full gate
go run ./scripts/check-go-quality.go
```

## 5. Debugging a stream that looks empty

1. Is an observer attached? `ToolOutputObserverFromContext(ctx)` must be non-nil. Only the Work and QC
   session phases inject one — `action "tool"` and `trap "probe"` deliberately do not.
2. Does the engine implement `StreamingEngine`? `DispatchEngine`, `PodmanEngine` and `HostEngine` do.
   A third-party engine without it still works, just buffered.
3. Did the budget already trip? Look for `StreamTruncatedNotice` in the archived JSONL.
4. Is `GateController.onEvent` bound? `RunQCPhase` binds it through `qcForwardEvent`; a controller
   built without `OnEvent` silently drops the event but still advances `LastActivity()`.

## 6. Non-goals

Do not add a new WebSocket topic, change the event schema, or touch `web/src/lib/logStream.ts`. The
streamer's trailing-`\n` contract is what makes the existing `DELTA_KINDS` renderer work unchanged.
