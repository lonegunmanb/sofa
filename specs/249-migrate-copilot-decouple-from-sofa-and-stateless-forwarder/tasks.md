# Tasks: Slice 249

1. [x] Update `plugins/sofa-harness-copilot/go.mod`/`go.sum`: remove sofa root module, add nib/sdk/go replace.
2. [x] Switch main.go/errors.go/sdk_iface.go/telemetry.go imports to nib/sdk/go + harnessv2.
3. [x] Rewrite server.go: delete ledgers/fake IDs; integrate TurnForwarder, PipeChannel event stream,
       v2 capabilities manifest, channel/subagent_id/sanitized args, MODEL_STEP_STARTED.
4. [x] Add session scrubber for hook + stream arguments_json parity.
5. [x] Migrate tests to harnessv2; add real TurnGate concurrency / ModifiedArgumentsJson / verify coverage.
6. [x] Run plugin tests, root tests, check-go-quality, nibboundary, nib harness verify --skip-llm-chaos.
7. [x] Write /.sofa/artifacts/summary.md with Production Wiring and Rerun & Compat Tests.
