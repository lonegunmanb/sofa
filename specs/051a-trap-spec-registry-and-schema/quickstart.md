# Quickstart — Slice 051a

## 1. Canonical examples

```hcl
trap "human" "review" {
  timeout = "30m"
  prompt  = "Review ${caller.name} on ${caller.work_branch}"

  option "approve" {
    label = "Approve"
  }
  option "reject" {
    label            = "Send back"
    require_feedback = true
  }

  pass_on = ["approve"]

  rework "changes" {
    on          = ["reject"]
    target      = caller
    max_reworks = 3
  }
}

trap "timer" "bake" {
  duration = "10m"
}

trap "probe" "ci" {
  tool          = "go_tool.check"
  poll_interval = "30s"
  pass_on       = ["ok"]
}

trap "github_pr" "merge" {
  source    = source.repo
  pr_number = action.github_pr.open.pr_number
  pass_on   = ["merged"]
}
```

Reference values (`sandbox`, `source`) are validated as block references with
`workerspec.ValidateBlockReference`, so unit tests may supply equivalent literal objects:

```hcl
trap "probe" "ci" {
  tool    = "go_tool.check"
  sandbox = { address = "sandbox.go_env", kind = "sandbox" }
  pass_on = ["ok"]
}

trap "github_pr" "merge" {
  source    = { address = "source.repo", kind = "source" }
  pr_number = 42
  pass_on   = ["merged"]
}
```

`dynamic` nested blocks are supported; because golden drops nested block labels during expansion, an
expanded `option` / `rework` block carries its identifier in an `id` / `name` argument:

```hcl
trap "human" "review" {
  prompt = "Review please"

  dynamic "option" {
    for_each = ["approve", "reject"]

    content {
      id    = option.value
      label = option.value
    }
  }

  pass_on = ["approve"]
}
```

## 2. Plan-time Go usage

```go
trapspec.Register() // idempotent; installs human, timer, probe, github_pr

// after golden.InitConfig + cfg.RunPlan()
for _, block := range golden.Blocks[trapPlannedBlock](cfg) {
    snapshot := block.TrapConfig() // deep clone, safe to mutate
    _ = snapshot
}
```

`TrapConfig()` is available on every trap block; the interface used by callers is

```go
type trapPlannedBlock interface {
    golden.Block
    TrapConfig() trapspec.TrapConfig
}
```

## 3. Commands

```bash
gofmt -l .
go vet ./...
go test ./internal/trap/spec/... ./internal/plan/... -run 'Trap|Plan|Display' -count=1 -v
go test ./... -count=1
```

## 4. Boundaries

`trap` blocks are declarative only in this slice:

- no runtime AfterChain `ARMED`/`WAITING_HUMAN`, no Dapr reminders, no rework counters
  (slice `051b`/`051c`);
- no planner `trapspec.Register()` call, no sandbox default derivation, no
  `ValidateWorkerFallbackTargets` ancestry validation (slice `051b`);
- no REST/WebUI trap cards (slice `051d`/`053`);
- `probe.tool` is not resolved against a tool registry here (slice `051b`/`052`).
