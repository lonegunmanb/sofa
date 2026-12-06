# Quickstart: Slice 115a

## Targeted RED / GREEN commands (sub-slice 1)

```bash
# RED — new symbols do not exist yet
go test ./internal/session/ -run 'TestCallerSource_SanitizeAndInterjectionPromptFencing' -count=1
go test ./internal/worker/runner/ -run 'TestMergePendingInterjectionsPreservesCallerSource' -count=1

# GREEN
go test ./internal/session/ -run 'TestCallerSource' -count=1
go test ./internal/worker/runner/ -run 'TestMergePendingInterjectionsPreservesCallerSource' -count=1
```

## Regression focus (must stay green)

```bash
go test ./internal/session/ -run 'TestRunWorkPhase_PreTurnInterjectionMergedIntoFirstTurn|TestFormatInterleavedTimeline|TestBoardGate' -count=1
go test ./internal/worker/runner/ -run 'TestPromptContract' -count=1
```

## Full gate sequence

```bash
gofmt -l .                                   # must print nothing
go vet ./...
go test ./internal/session/ ./internal/worker/runner/ -count=1
go test ./... -count=1
```

## Manual sanity checks

```bash
# no XML ever persisted in board text
grep -R "mcp_agent_guidance" internal --include="*.go" | grep -v "_test.go"

# exactly the declared production files changed (host runs git)
```

Expected matches for the grep: `internal/session/diary.go` only (the formatter). Any occurrence in
`internal/actor/node` would violate the raw-text contract.

## Deliberately not run

- `git add|commit|push|checkout|reset|clean|status` — the host owns checkpoints.
- No web build, no integration tag, no new module download.
