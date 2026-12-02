# Quickstart — Slice 051b

## 1. Plan a trap next to an action

```hcl
source "project" {
  url    = "https://github.com/example/repo.git"
  branch = "main"
}

sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}

harness "local" {}

model_provider "openai" {
  type     = "openai"
  endpoint = "https://api.openai.com/v1"
}

action "tool" "list_files" {
  tool = go_tool.list.id
}

trap "human" "review" {
  prompt  = "Review ${action.tool.list_files.result}"
  pass_on = ["approved"]

  option "approved" {
    label = "Approve"
  }

  rework "retry" {
    on     = ["approved"]
    target = caller
  }
}

worker "impl" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "sys"
  after         = [action.tool.list_files, trap.human.review]
}
```

`plan` accepts this; the exported plan contains `action.tool.list_files` (kind `action`),
`trap.human.review` (kind `trap`) and `worker.impl` whose `after` tuple carries one `action` and one
`trap` element.

## 2. Inspect the exported trap node

```go
exported, _ := cfg.ExportPlan(planner.ExportOptions{})
for _, node := range exported.Nodes() {
    if node.Kind == "trap" {
        fmt.Println(node.Address)                            // trap.human.review
        fmt.Println(node.Config.GetAttr("type").AsString())  // human
        fmt.Println(node.Config.GetAttr("pass_on"))          // ["approved"]
    }
}
```

The trap node is exported even when no `after` chain mentions it.

## 3. Round-trip `.sofaplan`

```go
encoded, _ := plan.Marshal(exported)
restored, _ := plan.Unmarshal(encoded)
// trap.human.review.Config.RawEquals(original.Config) == true
```

## 4. Probe sandbox default

```hcl
trap "probe" "health" {
  tool    = "http_check"
  pass_on = ["healthy"]
}
```

With exactly one root `sandbox`, the plan injects `sandbox = sandbox.go_env` (visible in the exported
`trap.probe.health` config). Zero sandboxes fail with
`trap "probe" "health" requires a sandbox, but the root module declares no sandbox block`; two
sandboxes fail with the ambiguity diagnostic. `trap "human"`, `trap "timer"` and `trap "github_pr"`
never receive a sandbox.

## 5. Rework routing on a merge host

```hcl
merge "integrate" {
  upstream = worker.impl
  sources  = worker.impl
  after    = [trap.human.review]
}
```

If `trap.human.review.rework` omits `target`, plan fails with:

```
trap trap.human.review rework "retry" is mounted on merge.integrate and must declare an explicit target = worker.<name>; rework targets may only default to caller on worker or dynamic_worker hosts
```

Writing `target = worker.impl` succeeds because `worker.impl` is a positive ancestor of the merge.
Pointing at a worker the merge does not depend on fails with
`trap rework target worker.other is not a positive ancestor of merge.integrate: worker merge.integrate fallback target worker.other is not a positive ancestor`.

## 6. Commands

```bash
go test ./internal/planner/... ./internal/worker/spec/... ./internal/merge/spec/... ./internal/trap/spec/... ./internal/plan/... -count=1
gofmt -l .
go vet ./...
go test ./... -count=1
```
