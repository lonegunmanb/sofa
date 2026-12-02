# Quickstart — 051d Actor trap runtime

## Validate the slice

```bash
gofmt -l .                       # must print nothing
go vet ./...
go test ./internal/actor/node/... ./internal/actor/run/... -count=1
go test ./... -count=1
```

## Try the behaviour in a test

```go
h := startAfterChainRun(t, "run-trap", `
trap "human" "review" {
  prompt  = "Ship it?"
  pass_on = ["approve"]

  option "approve" { label = "Approve" }

  option "reject" {
    label            = "Reject"
    require_feedback = true
  }

  rework "revise" {
    on          = ["reject"]
    max_reworks = 1
  }
}

trap "timer" "bake" {
  duration = "10m"
}

worker "w1" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "W1"
  after         = [trap.human.review, trap.timer.bake]
}
`)

// Completing the worker resolves the chain and parks it on the human card.
h.completeNode(t, "worker.w1", git.WorkBranchName(h.runID, "worker.w1"), shaW1, nil)

card := h.nodeCtrl.snapshot(h.runID, "worker.w1").cards[0]
_, err := h.runActor.OnNodeEvent(h.ctx, &node.NodeEventNotification{
    RunID:    h.runID,
    NodeAddr: "worker.w1",
    Epoch:    card.Epoch,
    Status:   node.StatusRunning,
    TrapAnswer: &node.TrapAnswer{
        CardID:         card.CardID,
        SelectedOption: "approve",
        Outcome:        "approve",
        Epoch:          card.Epoch,
    },
})
require.NoError(t, err)

// The timer step is ARMED with zero slots; fire its reminder after advancing the clock.
h.clock.Advance(11 * time.Minute)
h.runActor.ReminderCall(run.TrapTimerReminderName("worker.w1", 1), nil, "", "")
```

## Key invariants to remember

- `ARMED` and `WAITING_HUMAN` never occupy a container or a `sofa-worker` slot.
- The chain only dispatches the first non-`SUCCEEDED` step when it is `PENDING`.
- Trap answers never bump the epoch.
- `TrapReworkCounts` survives every reset and enforces `max_reworks`.
- `probe` / `github_pr` steps fail deterministically until slice 052.
