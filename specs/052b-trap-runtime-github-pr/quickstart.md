# Quickstart — wiring `052c` to the `github_pr` poll handler

## 1. Construct once, register with the dispatcher

```go
handler, err := trapRuntime.NewGitHubPRHandler(trapRuntime.GitHubPRHandlerOptions{
    APIBase: "",           // optional; httptest / Enterprise override
    HTTPClient: nil,       // nil -> 30s default
    LookupEnv: os.LookupEnv,
    ResolveSourceCred: func(address string) (*string, *string, bool) {
        // return the source block's token_ref / ssh_key_ref by address
    },
})
if err != nil { /* wiring bug */ }

dispatcher, err := trapRuntime.NewDispatcher(handler, probeHandler)
```

Do not cache a client: the handler builds one per tick from the resolved token, so token
rotation is observed automatically.

## 2. Poll one tick

```go
outcome, err := dispatcher.Poll(ctx, trapRuntime.PollRequest{
    Address:  step.Address,          // "trap.github_pr.review"
    TrapType: "github_pr",
    TrapName: step.Name,             // "review"
    Config:   step.TrapConfig,       // frozen plan snapshot, never mutated
    Caller:   evaluatedCaller,       // supplies commit_sha for the stale-SHA guard
    ArmedAt:  step.ArmedAt,
    Now:      clock.Now(),
    LookupEnv: scopedLookup,
})
```

`err != nil` means the tick failed (bad config, missing token, GitHub/transport error).
Never treat it as `WAITING`.

## 3. Consume the outcome (052c responsibilities)

```go
switch outcome.State {
case trapRuntime.PollPass:
    // outcome.Output is the 7-key {pr_number, outcome, state, merge_commit_sha, url,
    // branch, commit_sha} object; merge it into the step's plan value.

case trapRuntime.PollRework:
    // outcome.ReworkName / outcome.ReworkOn ("changes_requested" | "checks_failed") and
    // outcome.Summary (deterministic Markdown, <= 16000 bytes for checks).

case trapRuntime.PollPRClosed:
    // outcome.Details["decision_kind"] == "trap_pr_closed"
    // outcome.Details["options"] == "continue_rework,abort_run"
    // create the DecisionKindTrapPRClosed card, set WAITING_HUMAN, and branch on the
    // human answer ("continue_rework" -> AdvanceForRework, "abort_run" -> fail cleanly).

case trapRuntime.PollWaiting:
    // re-arm the reminder for trapRuntime.PollInterval(req.Config).
    // LastObserved is ready for trapRuntime.PollTimeoutError.
}
```

For `PollPass` with `outcome.UpdatedSHA != ""`, persist
`AfterStepRecord{UpdatedURL: outcome.UpdatedURL, UpdatedBranch: outcome.UpdatedBranch,
UpdatedSHA: outcome.UpdatedSHA}` so the next worker's `upstream` points at the merge commit.

## 4. Timeout (052c)

```go
if trapRuntime.PollExpired(req.ArmedAt, req.Now, req.Config.Timeout) {
    err := trapRuntime.PollTimeoutError(req.Address, *req.Config.Timeout, outcome.LastObserved)
    // unregister the reminder, mark the step FAILED with err
}
```

The handler itself performs no timeout enforcement.

## 5. Example customer HCL

```hcl
trap "github_pr" "review" {
  source          = source.origin
  pr_number       = action.github_pr.open.pr_number
  poll_interval   = "1m"          # omitted -> 1m
  checks_fail_fast = false        # default
  pass_on         = ["merged"]
  env_refs = {
    GITHUB_TOKEN = "SOFA_GH_TOKEN"
  }

  rework "fix_checks" {
    on = ["checks_failed"]
  }
  rework "address_review" {
    on = ["changes_requested"]
  }
}
```
