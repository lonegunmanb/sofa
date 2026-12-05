# Feature Specification — 075d Server `/hcl` + `/diverge`, RunActor `NodeOverrides`, `sofa diverge`

**Feature branch**: `075d-server-and-cli-diverge-workflow`
**Stage**: Stage 6 Batch 14 (slice 2 of 3)
**Status**: Implemented
**Depends on**: `061` (host-sandbox gate), `068` (log redaction), `075b` (base anchors + seeded
run clone), `075c` (HCL override merger + `self.*` evaluation)
**Reuses**: `internal/diverge` (`ExportNodeHCL`, `ApplyHCLOverride`, `WrapInlineBodyIfNeeded`,
`SymbolsFromPlan`), `internal/actor/run` seeded-run contract (`SeededNodes`, `SeededArtifacts`,
`SeededLedgerEntries`, `PinnedNodeBases`, `Lineage`).

## 1. Operator stories

### US-1 — Inspect the exact HCL a planned node will run (priority: P1)

An operator sees a run node fail in the dashboard. Before editing anything they open the node
inspector, which calls `GET /api/v1/runs/{run_id}/nodes/{node_id}/hcl`. The response carries the
node's effective HCL block (origin source, or the audited merged source when the node already
carries an override), the module symbols the block may reference (`sandbox.*`, `harness.*`,
`model_provider.*`, tool/mcp ids, `self.*`), and whether the node has committed work that a new
run can inherit (`has_work_head` / `work_head_sha`). Repeated editor opens must not re-download or
re-unzip the `.sofaplan` archive.

**Why P1**: without an exact source + symbol list the editor is a blind text box; without
`work_head_sha` the operator cannot resume from committed work.

### US-2 — Diverge a failed node into a self-contained new Run (priority: P1)

The operator submits `POST /api/v1/runs/{run_id}/nodes/{node_id}/diverge` with an HCL override
(merge or replace), optional `base_mode` (`base` default, `work_head` to resume from the node's
last commit), optional per-node overrides, and optional new-run `envs`/`secrets`. sofa creates a
brand new Run that:

- **reuses** every already `SUCCEEDED` node outside `{target} ∪ downstream` (artifacts, winning
  round logs, `sofa/base` + `sofa/work` branch refs re-anchored under the new run id, all in a
  single `git push` per repository),
- **re-executes** the target and its whole downstream subgraph with the override applied at
  dispatch,
- **never inherits** the source run's transient `RunOverrides`/`ScopeRun` secrets,
- survives deletion of the source run.

**Why P1**: this is the recovery loop of the product: edit → rerun downstream → keep green work.

### US-3 — CLI parity (priority: P2)

`sofa diverge <run_id> <node_addr>` with `--print-hcl`, `--hcl`, `-f/--override-file`,
`--from-head`, `--replace`, `-n/--namespace`, `-e/--env`, `--secret-env`. `--print-hcl` writes
the block verbatim to stdout and exits 0 with no extra logging so it can be redirected to a file,
edited, and fed back with `-f`.

### US-4 — Overrides survive actor reload and are applied at dispatch (priority: P1)

`RunActor` persists `NodeOverrides` with run state and applies them in the dispatch path (worker,
`dynamic_worker` expansion, `merge` evaluation), recomputing `RequiredEnvKeys` from the *effective*
config so a switched `harness`/`model_provider`/`tool`/`mcp_server` pulls its credentials, and
merging sensitive values referenced through `self.*`/`var.*` into the existing 068 scrub list.

## 2. Invariants

1. **Guard order is fixed and observable.** `404` (unknown run/node) → `409` (unfinished transitive
   upstream, or `work_head` requested with no committed head) → `422` (override outside the reset
   subgraph, invalid HCL/contract violation, missing env refs) → `403` (host sandbox without the
   operator flag).
2. **Zero inheritance of source-run transient secrets.** The new run is started with only the
   target namespace + global scopes + this request's explicit `Envs`/`Secrets`. The source run's
   `RunOverrides` and its `ScopeRun` entries are never read or copied.
3. **Exactly one anchor push per repository.** Branch anchors are grouped by `repo_url` and pushed
   with one `AnchorBranchesAtCommits` call per repository (never per node).
4. **No sensitive plaintext in responses, logs, or error bodies.** Every error body passes through
   `redactText`; the HCL endpoint returns source text only (never resolved `env`/`secret` values).
5. **Reused nodes never carry an override.** An override keyed by a node outside the reset subgraph
   is rejected `422`; the actor independently rejects an override for a seeded/reused node.
6. **`upstream`, `terminate_tool_id`, `for_each`, `depends_on`, `self` are read-only** in an
   override (`075c` contract guards).
7. **Archive reuse is keyed by `PlanSHA256`** and bounded; the cache never holds a mutex across blob
   I/O and never leaks a temp directory.
8. **No golden re-implementation.** HCL decoding stays in `internal/diverge`/`golden`; the actor and
   server only call the existing APIs.

## 3. Failure and recovery cases

| Condition | Status | Body |
|---|---|---|
| Unknown run or node | `404` | `{"error": "..."}` |
| Transitive upstream not `SUCCEEDED` | `409` | `{"error": "...: worker.plan is FAILED"}` |
| `base_mode=work_head` with no work head | `409` | `{"error": "..."}` |
| Override for a node outside the reset subgraph | `422` | `{"error": "...", "diagnostics": [...]}` |
| Invalid HCL / unknown attr / contract tamper | `422` | `{"error": "...", "diagnostics": [{line,column,...}]}` |
| Missing required env refs | `422` | `{"error": "...", "missing_keys": [...]}` |
| Host sandbox without flag | `403` | `{"error": "<hostSandboxRejection>"}` |
| `BranchAnchorer` not configured | `503` | `{"error": "..."}` |
| `StartRun` rejected | `409`/`400` after artifact/anchor cleanup | `{"error": "..."}` |

## 4. Measurable acceptance criteria

| # | Criterion | Test |
|---|---|---|
| AC-1 | `GET …/hcl` returns parseable HCL, `has_work_head=true`, `work_head_sha=shaWork1`, no secret plaintext | `TestDivergeEndpoint_ClonesUpstreamAppliesHCLOverrideAndSurvivesSourceDelete` |
| AC-2 | Second `GET …/hcl` performs **zero** additional blob downloads | same test (counting blob store) |
| AC-3 | `POST …/diverge` returns `201`, `run-2`, `parent_run_id=run-1`, `base_mode=work_head` | same test |
| AC-4 | New run is started with `SeededNodes` for `worker.plan` only, `PinnedNodeBases[worker.impl].BaseSHA == shaWork1`, and the overlay on `worker.impl` | same test |
| AC-5 | Exactly one anchor call per repository, carrying `sofa/base/run-2/*` + `sofa/work/run-2/*` refs | same test (counting anchorer) |
| AC-6 | After `DELETE run-1`, `run-2` still serves `worker.plan` logs and artifact content | same test |
| AC-7 | Unfinished upstream → `409` naming the node | `TestDivergeEndpoint_GuardsUnfinishedUpstreamInvalidHCLAndHostSandbox` |
| AC-8 | Override of reused upstream / tampered `terminate_tool_id` → `422` with non-empty `diagnostics` carrying `line:column` | same test |
| AC-9 | Host sandbox override without `--allow-host-sandbox` → `403` | same test |
| AC-10 | Source run `ScopeRun` secret never appears in the new run's start request | same test |
| AC-11 | `--print-hcl` emits only the HCL plus a single trailing newline | `TestCLIDiverge_PrintHCLAndInlineOverride` |
| AC-12 | `--from-head --hcl 'model = "gpt-5"'` sends `base_mode=work_head`, `inline_hcl`, prints the new run id | same test |
| AC-13 | Actor applies `NodeOverrides` to model/harness, recomputes `RequiredEnvKeys`, never logs raw override, rejects seeded nodes | `TestRunActor_NodeOverridesApplyAtDispatchAndSurviveReload` |
| AC-14 | Overrides round-trip through a state-manager reload | same test |
