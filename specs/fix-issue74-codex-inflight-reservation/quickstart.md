# Quickstart: Recover Stale Codex Tool Reservations

## Targeted validation

Run:

```sh
go test ./nib/harness/runtime ./internal/session -run 'Issue74|ToolExecutionComplete|Stale' -count=1
```

From `plugins/sofa-harness-codex` run:

```sh
go test ./internal/bridge ./internal/server -run 'PostToolUse|Outstanding|Failure' -count=1
```

Expected:

- failure-hook bridge payloads report `succeeded=false`;
- unresolved approved calls receive one terminal post-use frame when the turn ends;
- a completion event releases the matching reservation;
- stale handoff rejection text explains the plain-text end-of-turn reset.

## Package regression validation

```sh
go test ./nib/harness/runtime ./nib/session ./internal/session -count=1
cd plugins/sofa-harness-codex
go test ./... -count=1
```
