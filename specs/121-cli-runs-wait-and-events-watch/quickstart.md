# Quickstart: Slice 121

## Focused tests

```bash
go test ./internal/cli/ -count=1 -run 'TestCLIRunsWait|TestCLIEventsWatch'
```

## Whole quality gate

```bash
go run ./scripts/check-go-quality.go
```

## Try it against a dev server

```bash
go run ./cmd/sofa server --dev &

# submit a run, then block on it and print only the outputs
RUN=$(sofa runs list | head -1 | cut -f1)
sofa runs wait "$RUN" --output outputs | jq .

# chained from stdin
echo "{\"run_id\":\"$RUN\"}" | sofa runs wait --timeout 30m | jq .status

# one-shot trigger: wait for the next failure, then run a notification script
sofa events watch --event sofa.run.state_changed --target-state FAILED --once | jq .data.run_id
```

Exit codes: `0` success / count reached, `1` failed or deleted run, `2` bad usage,
`124` timeout, `130` Ctrl-C.
