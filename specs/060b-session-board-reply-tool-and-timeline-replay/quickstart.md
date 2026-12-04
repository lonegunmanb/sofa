# Quickstart: 060b

## Run the focused suites

```bash
go test ./internal/session/... -run 'BoardConversation|FormatInterleavedTimeline|Unreplied|PreTurn' -count=1
go test ./internal/worker/daemon/... -run 'EventKindLabels|CarriesSessionMetadata' -count=1
```

## Full verification gates

```bash
gofmt -l .
go vet ./...
go test ./... -count=1
go test ./internal/session/... ./internal/worker/daemon/... -count=1
```

## Manual interleaving smoke check

```go
out := session.FormatInterleavedTimeline(
    []session.TimelineCheckpoint{{Seq: 1, TimelineSeq: 3, FinalSHA: "aaa", Diary: diary}},
    []session.ConversationEntry{
        {ID: "1", TimelineSeq: 1, Kind: session.ConversationKindHumanMessage, Text: "please fix"},
        {ID: "2", TimelineSeq: 2, Kind: session.ConversationKindAgentReply, Text: "on it"},
    },
    1,
)
```

The rendered text must start with the human message, then the agent reply, then the checkpoint
block immediately followed by the restored-watermark line.
