# 050b — Quickstart

## 1. What this slice adds

`action` blocks are declarative only; hosts (`worker`, each `dynamic_worker` instance, `merge`) may
run a serial `after` chain that the RunActor owns, persists (`after_steps`) and gates the DAG on.

```hcl
action "tool" "list_files" {
  tool_id = go_tool.ls.id
  config {
    path = caller.work_branch
  }
}

action "git_push" "push" {
  source = source.project
  config {
    branch = caller.work_branch
  }
}

worker "impl" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "Implement the task."
  prompt        = "…"
  after         = [action.tool.list_files, action.git_push.push]
}

merge "integration" {
  upstream = source.project
  sources  = [worker.impl]
  after    = [action.git_push.push]
}
```

## 2. How to observe a chain

- `RunActor.GetRunState` → `nodes[]` with `after_steps[]` per host (authoritative).
- `NodeActor.GetState` → `after_steps[]` mirror for `worker`/`dynamic_worker` instances.
- `go test ./internal/actor/run/ -run TestRunActor_AfterChain -count=1` (Tier 1, fakes).
- `go test -tags integration ./internal/actor/run/ -run TestIntegration_AfterChain -count=1`
  (Tier 2, real Dapr harness + bare git repos).

## 3. Local verification

```bash
gofmt -l .
go vet ./...
go build ./...
go test ./... -count=1
go test -tags integration ./internal/actor/run/... -count=1
```

## 4. Failure / pause behaviour cheat sheet

| Situation | Behaviour |
|-----------|-----------|
| action step fails | step `FAILED`, host `FAILED`, run `FAILED` |
| no healthy worker | step `FAILED` ("no healthy worker available"), run `FAILED` |
| `PauseRun(planned)` while a step is `RUNNING` | run `PAUSING`, then `PAUSED` when the callback lands |
| `ResumeRun` | interrupted step back to `PENDING`, `SUCCEEDED` steps kept, dispatch restarts there |
| `RerunNode` on the host or an upstream | chain cleared (target + cascade), re-seeded from the new outcome |
| stale callback (`Epoch` older than the host record) | dropped, `IgnoredStale: true`, no mutation |
| duplicate callback for a settled step | `Duplicate: true`, no mutation |
