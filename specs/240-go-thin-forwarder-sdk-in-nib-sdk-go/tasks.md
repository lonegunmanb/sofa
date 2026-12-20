# Slice 240 Tasks — Go Thin Forwarder SDK

- [x] T001 (red) Write `nib/sdk/go/forwarder_test.go` covering causal flush ordering with slow `PreFlushHook` + dual `PipeChannel` backlogs, empty `tool_call_id` passthrough, `HostToolNamespace`, `CapabilitiesBuilder` negatives, pipe/barrier FIFO/close/cancel, nil/closed error paths.
- [x] T002 Implement `nib/sdk/go/manifest.go`: `HostToolNamespace` default `nib_host`, prefix generate/strip/anti-double-interception, `CapabilitiesBuilder` protocol version 2 lock + builtin tool startup validation.
- [x] T003 Implement `nib/sdk/go/pipe_queue.go`: generic FIFO `PipeChannel[T]`, `PreFlushHook`, `DrainBarrier` multi-pipe barrier coordination.
- [x] T004 Implement `nib/sdk/go/forwarder.go`: single-write-lock `TurnForwarder`, correlation routing, empty `tool_call_id` passthrough, `EmitModelStepStarted`, flush worker `PreFlushHook -> DrainBarrier -> FlushAck`.
- [x] T005 Run `cd nib/sdk/go && go test -race -count=1 ./...`, verify `go list -m all` has zero `sofa`/`dapr`, run `golangci-lint run ./...`, `go run ./cmd/nibboundary ./nib/...`, and `go run ./scripts/check-go-quality.go`.
- [x] T006 Write `/.sofa/artifacts/summary.md` with `## Production Wiring` and `## Rerun & Compat Tests`.
- [x] T007 (QC-001 red/green) Add `TestPipeChannel_EOFBarrierRace` and make `PipeChannel` empty/EOF consumer-exit atomic with barrier injection under one mutex (`popOrClosed`).
- [x] T008 (QC-002/003 red/green) Add concurrent empty-ID wire-order and canceled empty-ID response-position tests; register host-tool waiters under `sendMu` with the wire send, retain discard-on-response waiters for already-sent canceled calls, and clear waiters on terminal close/failure.
- [x] T009 (QC-004 red/green) Extend `TestHostToolNamespace_ResolveGenerateStrip` for bare `mcp_`-prefixed names; reject only own-prefixed or genuine nested `mcp__<server>__<tool>` wrappers in `StripHostTool`.
