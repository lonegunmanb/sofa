# Quickstart — Slice 051c

## Goal

Expose planned trap values in the Apply-time `hcl.EvalContext` and evaluate `trap` steps
inside an `after` chain.

## Example plan

```hcl
trap "human" "review" {
  prompt   = "Review ${caller.commit_sha}"
  bind_sha = caller.commit_sha
  option "approve" { label = "Approve" }
  pass_on = ["approve"]
}

action "github_pr" "open" {}

worker "build" {
  after = [trap.human.review, action.github_pr.open, trap.timer.bake]
}
```

## Build the context

```go
ctx, err := applyeval.BuildEvalContext(planned, applyeval.RuntimeState{})
// ctx.Variables["trap"].human.review.type   == "trap"
// ctx.Variables["trap"].human.review.outcome is unknown; no "id"/"*_expr" keys
```

## Resolve the chain

```go
steps, err := applyeval.EvalAfterChain(ctx, applyeval.AfterHost{
    Node: nodeByAddress(planned, "worker.build"),
})
// [{0 trap trap.human.review}, {1 action action.github_pr.open}, {2 trap trap.timer.bake}]
```

## Evaluate a trap step

```go
out, err := applyeval.EvalAfterStepConfig(ctx, planned, steps[0], callerState, nil)
// out.prompt    == "Review <sha>"
// out.bind_sha  == "<sha>"
// out.artifacts == ()          (empty tuple when unset)
// out is wholly known
```

## Verify

```bash
go test ./internal/applyeval/ -run 'Trap' -count=1 -v
go test ./internal/trap/spec/ ./internal/planner/ ./internal/actor/run/ -count=1
gofmt -l .
go vet ./...
go test ./... -count=1
```
