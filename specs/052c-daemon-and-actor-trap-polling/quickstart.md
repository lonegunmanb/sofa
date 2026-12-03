# Quickstart — Slice 052c

## Targeted test packages

```bash
# 1. Config evaluation helper
go test ./internal/applyeval/... -run 'TestEvalPollTrapConfig' -count=1 -v

# 2. Daemon poll_trap endpoint
go test ./internal/worker/daemon/... -run 'TestWorkerDaemon_PollTrap' -count=1 -v

# 3. RunActor poll state machine
go test ./internal/actor/run/... -run 'TestRunActorTrap(Probe|GitHubPR|PRClosed|PollColdStart)' -count=1 -v

# 4. Regression: existing 051 timer/human traps
go test ./internal/actor/run/... -run 'TestRunActor_Trap' -count=1
```

## Full gates (run in this order from the repo root)

```bash
gofmt -l .
go vet ./...
go test ./internal/applyeval/... ./internal/worker/daemon/... ./internal/actor/run/... ./internal/actor/node/... -count=1
go test ./... -count=1
```

Tier 2 (real `daprd`, real worker daemon, real periodic actor reminder):

```bash
go vet -tags integration ./internal/worker/daemon/ ./internal/actor/run/
go test -tags integration -run 'TestWorkerDaemon_PollTrapOverRealDapr|TestIntegration_AfterChain_ProbeTrapPolledByRealReminder' \
  ./internal/worker/daemon/ ./internal/actor/run/ -count=1 -v
```

`TestWorkerDaemon_PollTrapOverRealDapr` invokes `poll_trap` through a real `dapr.Client` and
asserts the frozen JSON keys plus WAITING→PASS; `TestIntegration_AfterChain_ProbeTrapPolledByRealReminder`
drives an armed probe trap to `SUCCEEDED` with a real periodic reminder. Both tests **skip**
with an explicit message when the `daprd` binary is missing (`$PATH` or `~/.dapr/bin`), so this
gate stays deterministic on machines without Dapr.

## Minimal workflow example

```hcl
# probes.sofa.hcl
variable "github_token" {
  type      = string
  sensitive = true
  default   = env("GITHUB_TOKEN")
}

sandbox "go_env" {
  runtime = "podman"
  image   = "golang:1.23"
}

harness "copilot" {
  plugin = "sofa-harness-copilot"
}

tool "ci_status" {
  type    = "exec"
  command = ["sh", "-c", "cat /workspace/ci.json"]
  output  = "json"
}

worker "w1" {
  harness = harness.copilot
  source  = source.project
}

worker "w2" {
  harness = harness.copilot
  source  = source.project

  after = [
    trap.probe.ci_ready,
  ]
}

trap "probe" "ci_ready" {
  tool          = tool.ci_status
  sandbox       = sandbox.go_env
  poll_interval = "1m"
  timeout       = "45m"
  pass_on       = ["ready"]
}

worker "w3" {
  harness  = harness.copilot
  source   = source.project
  upstream = worker.w2

  after = [
    trap.github_pr.merge_gate,
  ]
}

trap "github_pr" "merge_gate" {
  poll_interval    = "2m"
  timeout          = "72h"
  pr_number        = 42
  checks_fail_fast = true
  env_refs = {
    GITHUB_TOKEN = "github_token"
  }
}
```

Behavior:

- `trap "probe"` polls the tool every `poll_interval` (default `1m`); the tool must print
  `{"status":"pending"|"ready","summary":...,"payload":...}`. `ready` is `PASS`.
- `trap "github_pr"` reads the PR from the action GitHub API base; merged → `PASS` with
  `(base.ref, merge_commit_sha)` adopted upstream; closed without merge → a
  `trap_pr_closed` card offering `continue_rework` / `abort_run`.
- Between ticks the run holds **no** worker slot and **no** container.

## Dev-mode probe

A probe whose sandbox uses `runtime = "host"` only works in single-node dev mode:

```bash
sofa server --dev
```

Outside `--dev`, the daemon rejects the request with
`... is only allowed in single-node "sofa server --dev" mode` before executing anything.