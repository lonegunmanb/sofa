# Research — 075d

Findings from inspecting the actual code (AGENTS §2) that shaped the design.

## R-1 Why the server anchors once per repository instead of per node

`internal/git/cli.go` already exposes

```go
func (a *CLIAdapter) AnchorBranchesAtCommits(ctx context.Context, repoURL string, specs []BranchAnchorSpec, auth AuthConfig) error
```

which builds one temp repository, performs a single deduped fetch and one multi-refspec push.
A diverged run can reuse dozens of nodes; calling `AnchorBranchAtCommit` per node would pay one
remote handshake per node (tens of seconds) and can partially fail mid-way, leaving a torn clone.
Grouping `BranchAnchorSpec`s by `repo_url` and calling the batch API exactly once per repository is
both the fastest and the only atomic-per-repository option. Verified by the existing
`anchor_integration_test.go` usage of `AnchorBranchesAtCommits`.

## R-2 Archive-cache keying by `PlanSHA256`

`internal/server/vars_handlers.go` already solved the same problem for input variables:
`planCacheKey(resp)` prefers the immutable archive digest and only falls back to the blob key, and
`planVarsEntry` deliberately stores a **filesystem-free** projection because the extraction
directory is removed before caching. The HCL endpoint needs the same avoidance of repeated S3
downloads, but it needs the immutable `*plan.Plan` (node `Origin.Source`, `Config`, `Tools`) rather
than a variable projection. `plan.LoadArchive` returns a `LoadedArchive` whose `Plan` is a
deep-copied immutable value, so caching just the `*plan.Plan` is safe after the extract dir is
removed. The cache is bounded (FIFO) and the mutex is never held across blob I/O.

## R-3 Override storage shape: `OverlayHCL` + `Mode` + audited `MergedHCL`

`diverge.ApplyHCLOverride` accepts `OriginalHCL`, `Override`, `Mode`, an `EvalCtx`, a `Self` snapshot
and `InheritedWorkerDefaults`, and returns `MergedHCL` plus the decoded `Worker`, `DynamicWorkers`
or `Merge` config. Persisting the **overlay** (operator input) keeps the audit trail replayable
against the immutable plan; persisting the **merged HCL** records exactly what the run executed.
Re-applying `ApplyHCLOverride` at dispatch is required anyway because the `self.*` snapshot depends
on the runtime state of upstream nodes, which is not known when the diverge request is accepted.

## R-4 How the actor applies an override at dispatch

`prepareWorkerDispatchLocked` already receives the `plan.NodeSpec` (`plannedNode`) and a decoded
`workerspec.Config` (`mat`), and it currently discards `plannedNode` (`_ = plannedNode`). The hook
is therefore exact and local:

1. Look up `st.NodeOverrides[rec.CanonicalAddress]`.
2. Call `diverge.ApplyHCLOverride` with `OriginalHCL = plannedNode.Origin.Source`,
   `Override = overlay`, `Mode`, `EvalCtx` (the reconcile scope context), `Inherited`
   (`ResolveInheritedWorkerDefaults(evalCtx)`) and a `Self` snapshot built from `mat`.
3. On diagnostics, fail the dispatch with a positional error (never a silent fallback).
4. On success, use the returned config as the effective config for this dispatch and persist
   `MergedHCL` for audit.

`dynamic_worker` instances use the per-child item name as short name so the override can target
`dynamic_worker.dyn["k"]`; `merge` evaluation goes through the same helper before
`EvalMergeBase` results are consumed.

`RequiredEnvKeys` is recomputed because `actorcfg.ExtractNodeEnvRefs` only sees the immutable plan
node. The override may switch `sandbox`/`harness`/`model_provider` or add tool/MCP ids whose
credential refs live on other plan nodes. The union is computed by resolving the effective config's
resource addresses and added tool/MCP ids against the plan (the same node kinds
`internal/actor/config/plan_refs.go` already understands) and asking
`actorcfg.ExtractNodeEnvRefs` for each resolved node.

## R-5 Why `self.*`/`var.*` secrets join the 068 scrub list

`collectSensitiveVarValues(loaded.Plan)` already harvests sensitive input-variable values for
`node.StartOrResumeReq.SensitiveVarValues`. An override that interpolates a sensitive value directly
(`prompt = "token ${var.api_token}"`) produces a decoded cty value carrying golden's sensitive mark;
that value must join the same scrub list, otherwise the 068 redactor would miss it. Values are
collected from the decoded effective config, never from the raw override text.

## R-6 Control-plane projections available to the server

The server only sees `Backend.GetRunState` (`GetRunStateResp`) and `Backend.GetNodeState`.
`NodeRunSummary` exposes `CommitSHA`/`DependsOn` but not `BaseSHA`; `GetRunStateResp` does not
expose the per-node overrides. Both are needed to satisfy the frozen wire contract
(`base_sha`, effective HCL). Additive fields are the least invasive correct option and are
backward compatible with the Dapr actor DTO and the web client (extra JSON fields are ignored).

## R-7 Guard 4 status code

The blueprint allows `403` or `422`. `403 Forbidden` is chosen because the request is understood and
refused on policy grounds (privilege escalation to the host), and it matches the wording of the
`061` gate (`hostSandboxRejection`). A `422` would imply the payload itself is wrong.

## R-8 Reset-subgraph computation

`NodeRunSummary.DependsOn` is the projection of the graph-bearing edges (workers, merge hosts,
modules, preserve anchors) and explicitly excludes plan-local resource blocks. It is therefore the
correct and cheap source for both "transitive upstreams" and "downstream closure" without walking
`plan.NodeSpec.Dependencies` (which includes resource nodes that can never be ready-checked).
