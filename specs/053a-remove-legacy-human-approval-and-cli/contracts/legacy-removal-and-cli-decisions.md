# Contract — legacy removal + trap-aware CLI decisions

## 1. Plan-time errors (exact strings)

| Input | Error |
| :--- | :--- |
| `worker "w" { human_approval = "required" }` | `unsupported argument "human_approval" in worker block` |
| `merge "m" { human_approval = "optional" }` | `unsupported argument "human_approval" in merge block` |
| `workers = list(object({ human_approval = "required", ... }))` | `unsupported argument "human_approval" in worker block` |
| `fallback "x" { on = ["human_returned_upstream"] }` | `fallback "x" has invalid trigger "human_returned_upstream"` |

The worker/merge object errors are produced by the existing `golden` decoders through the
existing whitelist maps. No new validation code is added.

## 2. `.sofaplan` shape

Worker and merge config objects no longer contain a `human_approval` attribute:

```go
// planner/export.go
cty.ObjectVal(map[string]cty.Value{
    // ...
    "writable_paths": stringListVal(cfg.WritablePaths),
    "checkpoint_every_rounds": ...,
})
// no "human_approval" key
```

Loading a legacy archive that still has `human_approval` succeeds; `applyeval` ignores it:

```go
cfg, err := decodeWorkerConfigFromPlanVal(legacyVal, "worker.plan")
// err == nil
// cfg has no HumanApproval field at all
```

## 3. REST `POST /api/v1/decisions/{id}/respond`

Request body (only these fields are accepted/forwarded):

```json
{
  "run_id": "run-1",
  "node_addr": "worker.build",
  "selected_option": "approve",
  "answer_text": "looks good"
}
```

`approved`, `returned_upstream`, `return_fallback`, `commit_sha` and `artifact_ids` are no
longer parsed and no longer forwarded to `node.SubmitDecisionReq`.

`GET /api/v1/runs/{run_id}/nodes/{node_id}` no longer returns `pending_publication` or
`approval`. Trap cards continue to arrive through `decision_cards` with
`kind`, `trap_type`, `trap_name`, `trap_options`, `commit_sha`, `artifact_ids`, `artifacts`.

## 4. CLI

### `sofa apply` decision hint

`trap_human`:

```
[decision] pending <card-id> on <node> (kind=trap_human)
  prompt: <card.Question or card.Context>
  context: <card.Context>            # when distinct from the prompt
  trap: <trap_type>/<trap_name>
  bound commit: <commit_sha>
  bound artifacts: 2 (art-1, art-2)
  options:
    - approve: Approve
    - rework: Rework [feedback required]
  respond: sofa decisions respond <card-id> --choice <option-id> [--comment "..."]
```

`trap_pr_closed`:

```
[decision] pending <card-id> on <node> (kind=trap_pr_closed)
  prompt: <question>
  trap: github_pr/<trap_name>
  bound commit: <commit_sha>
  choices:
    - continue_rework: run another rework round
    - abort_run: abort this run
  respond: sofa decisions respond <card-id> --choice <continue_rework|abort_run> [--comment "..."]
```

`request_decision` / `pause_for_human`: unchanged
`respond: sofa decisions respond <card-id> --choice <value> (or --comment "...")`.

No stdin prompt is added; `sofa apply` never blocks waiting for input.

### `sofa decisions respond <card-id>`

Flags: `--choice`, `--comment`, `--run`, `--node` (client flags unchanged). Removed:
`--approve`, `--reject`, `--return-fallback`, `--commit-sha`, `--artifact-id` → now unknown
flags.

Validation when the card is resolvable via `GET /api/v1/decisions`:

| Card kind | Rule | Failure |
| :--- | :--- | :--- |
| `trap_human` | `--choice` required | usage error: `--choice is required for trap_human card <id>` |
| `trap_human` | choice must be a declared option ID | usage error listing valid IDs |
| `trap_human` | `require_feedback` option needs non-blank `--comment` | usage error mentioning feedback, request not sent |
| `trap_pr_closed` | `--choice` ∈ {`continue_rework`,`abort_run`} | usage error listing the two choices |
| `request_decision` / `pause_for_human` | permissive (current behavior) | server decides |

When the card cannot be resolved, no client-side validation is performed; the server stays
authoritative.

### `sofa decisions list`

One line per card:

```
<card-id>	run=<run>	node=<node>	kind=<kind>	status=<status>	trap=<type>/<name>	commit=<sha|->	artifacts=<n>	options=<ids|json>
```

## 5. Residue audit (must be zero)

```
grep -rn "human_approval\|HumanApproval\|human_returned_upstream\|PendingPublication\|ApprovalRecord\|DecisionKindHumanApproval" --include=*.go .
grep -rn "human_approval\|human_returned_upstream" docs/hcl-contract.md docs/architecture-contract.md README.md readme-en.md examples/
```
