# Quickstart: Recover Orphaned Codex Tool Calls After Mid-Turn Interjection

## Targeted validation

Run:

```sh
go test ./nib/session -run 'Issue82|Orphaned|Deferred|Recovery' -count=1
```

From `plugins/sofa-harness-codex` run:

```sh
go test ./internal/server -run 'Issue82|Orphaned|Interrupted' -count=1
```

Expected:

- `No tool output found for tool call ...` is classified as recoverable `INTERNAL` HTTP 400, including JSON envelopes and digit-bearing call IDs;
- auth/config/quota/context-limit failures remain permanent and trigger no reset;
- an interrupted in-flight tool turn settles before the next turn, and the next turn's orphan error triggers bounded fresh-thread/session recovery;
- a mid-flight interjection drain emits one event, returns no unsafe hook `AdditionalContext`, and is delivered at the next safe boundary or fresh-session recovery prompt;
- persistent orphan errors stop after two resets and surface the original error.

## Full package validation

```sh
go test ./nib/session ./internal/session -count=1
cd plugins/sofa-harness-codex
go test ./... -count=1 && go vet ./... && golangci-lint -c ../../.golangci.yml run ./...
cd ../..
go run ./cmd/hookspurity ./nib/... ./internal/...
go run ./scripts/check-go-quality.go
```
