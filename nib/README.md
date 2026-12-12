# `nib` — domain-agnostic distributed DAG substrate

`nib` is the reusable half of `sofa`: a distributed, human-in-the-loop DAG workflow substrate built
on `golden`, Dapr Actors and a zero-credential blob plane. It carries **no software-factory or
research domain model**. Products such as `sofa` and `r42` keep their own HCL blocks, schemas and
node executors and import `nib/...` for everything else.

Import path: `github.com/lonegunmanb/sofa/nib/...`.

## Dependency firewall

`nib/...` (including every `nib/..._test` package) must never import `github.com/lonegunmanb/sofa/internal/...`,
`.../cmd/...` or `.../tools/...`. The rule is enforced by `cmd/nibboundary` from
`scripts/check-go-quality.go` and locally by:

```bash
go run ./cmd/nibboundary ./nib/...
go list -deps ./nib/examples/minimal_domain | grep 'sofa/internal' # must print nothing
```

The only shared non-`nib` runtime package is the neutral plugin wire contract under `pkg/harnessplugin`.
A downstream module therefore depends on `nib` exactly as an external consumer would, and `nib/` can
later be split into its own repository without touching a single import inside it.

## Layer map

`nib` is layered L0 → L3. Dependencies point downward only.

| Layer | Packages | Responsibility |
| :--- | :--- | :--- |
| **L0 infrastructure** | `brand`, `protocol`, `redact`, `blob` (+ `presigned`, `s3`), `daprhost`, `actor/relay`, `actorrt`, `actorspec`, `specgen`, `sched`, `sysinfo`, `devicehealth`, `spec`, `config`, `module`, `variableschema`, `gitx` | Product prefixes, wire types, secret scrubbing, local/S3/presigned blob stores, Dapr host, model-driven actor runtime, multidimensional/GPU/taint scheduler, hardware probing, shared HCL spec primitives, Git branch identities |
| **L1 execution & tools** | `plan`, `checkpoint`, `artifact`, `sandbox/*`, `harness/*`, `provider`, `mcp/*`, `tool/*`, `hcloverride` | `.sofaplan` archives, blob checkpoint envelopes, artifact packing/import, multi-runtime sandboxes, plugin harness runtime/installers, model providers, MCP surfaces, out-of-band tool IPC |
| **L2 cluster & session** | `actor/registry`, `session`, `worker/executor`, `worker/daemon` | `ProcessRegistryActor` slot scheduling, generic session gates/diary/watchdog/recovery, the worker execution SPI, the worker daemon (leases, heartbeat, self-fence, pause, sidecar, logs) |
| **L3 orchestration & control plane** | `actor/node`, `actor/run`, `actor/mcpjournal`, `server`, `mcpserver` | `NodeActor` epoch fences, checkpoints, decisions/interjections and cooperative pause; `RunActor` DAG advance, dynamic expansion, `after` chains, reminders and promotion; the REST/WS/MCP control-plane shell |

`nib/examples/minimal_domain` is a complete L0→L3 assembly in one process; see
[`examples/minimal_domain`](./examples/minimal_domain).

## SPI seams you implement

A product supplies its domain; `nib` supplies orchestration. The seams below are the whole contract.

| Seam | Package | What a product provides |
| :--- | :--- | :--- |
| `brand.Config` | `nib/brand` | `AppName`, `PubSubName`, `EnvVarPrefix`, `PlanExtension`, `ToolPrefix`, container root, branch namespaces (`brand.DefaultSofa()` is only a default). |
| HCL blocks / planner | `golden` + `nib/plan` | Custom `golden.RegisterBlock` types and a planner that freezes them into `plan.Plan`/`NodeSpec` inside a `.sofaplan` (or product-suffixed) archive. |
| `executor.NodeExecutor` | `nib/worker/executor` | `ExecuteNode(ctx, ExecuteNodeRequest, ExecutionEnv) (ExecuteNodeResult, error)`: run one epoch of one node, raise `DecisionRequest`, yield on `ExecutionEnv.PauseRequested`, write checkpoints/artifacts. |
| `daprhost.NewActorStateManager` | `nib/daprhost` | Bind each actor to a daprhost-managed Dapr client. Pass `nil` to select `actorrt.MemHarness`, which is what the E2E example does. |
| `executor.NodeControlPlane` | `nib/worker/executor` | Epoch-fenced worker→actor callbacks: checkpoint lifecycle, interjection drain, branch registration, board messages. A Dapr stub exists for distributed workers; `miniControlPlane` shows the in-process form. |
| `node.WorkerDispatcher` | `nib/actor/node` | Route `start_node` / `abort_node` / `pause_node` to the selected worker app (Dapr service invocation in production). |
| `node.RunNotifier` | `nib/actor/node` | Deliver `NodeEventNotification` to the owning `RunActor` and return the `protocol.AckVerdict` driving the node outbox. |
| `run.RunHooks` | `nib/actor/run` | Evaluate product HCL at Apply time: `EvalReadyWorker`, `EvalAfterChain`, dynamic expansion, outputs, domain callbacks. Embed `run.NoopRunHooks` and override only what the DSL needs. |
| `run.NodeController` / `run.MergeController` | `nib/actor/run` | Talk to node/merge hosts (Dapr client stubs in distributed mode). |
| `executor.GitAdapter` | `nib/worker/executor` | The host Git boundary. A non-Git product may return opaque commit tokens and implement `AnchorBranchAtCommit` as a no-op, exactly like `stubGitAdapter`. |
| `artifact.Service` / `blob.Store` | `nib/artifact`, `nib/blob` | Artifact publication and checkpoint/plan storage. `LocalStore` runs everything in memory/on disk; S3/presigned stores keep workers credential-free. |
| `server.Backend` | `nib/server` | The REST/WS shell's view of Run/Node/decision/config state. Implement it over local actors (`miniBackend`) or use `server.NewDaprBackend` for real Actors. |
| `daemon.Options` reporters | `nib/worker/daemon` | `NodeResultReporter`, registry client, blob store, sidecar manager. Owns lease release, logs, pause flags and `NodeOutcome` delivery. |

## Minimal assembly

`nib/examples/minimal_domain` is the canonical reference. It registers a two-label
`research "brief" "daily"` `golden` block, builds a `.miniplan` archive, and wires:

```text
nib/brand (mini-research / MINI_VAR_ / .miniplan)
  -> nib/plan .miniplan archive
  -> nib/daprhost actor state-manager seam (nil client -> actorrt.MemHarness)
  -> nib/actor/gen/registry ProcessRegistryActor (slot claim)
  -> nib/actor/node NodeActor + nib/actor/run RunActor
  -> nib/worker/daemon WorkerDaemon + custom executor.NodeExecutor
  -> nib/artifact report.md -> nib/blob checkpoint/artifact blobs
  -> nib/server REST: POST /api/v1/runs, decisions, board messages, pause/resume, artifact content
```

The end-to-end test runs the whole loop with **zero external services**:

```bash
go test ./nib/examples/minimal_domain/... -v -count=1
```

It observes `.miniplan` upload → registry slot dispatch → custom executor → `WAITING_HUMAN` decision
→ REST answer → board interjection → cooperative pause → resume → blob checkpoint → published
artifact → evaluated output → `SUCCEEDED`, and asserts that no example file imports a forbidden
`sofa/internal`, `sofa/cmd` or `sofa/tools` package.

## Adopting `nib` from `r42`

1. `go get github.com/lonegunmanb/sofa`
2. Define your own `brand.Config` (for `r42`, e.g. `AppName: "r42"`, your plan suffix, env prefix and
   branch namespaces). Do not fork `nib/brand`; pass the value into every seam that accepts one.
3. Keep `research`, `collection_qc`, `closed_research`, `starlark` and `markitdown` blocks in `r42`:
   register them with `golden.RegisterBlock` and plan them into `nib/plan` nodes.
4. Implement `executor.NodeExecutor` as `r42NodeExecutor` (Collection → Research → Final QC,
   evidence/quote ledgers, `ask human`). Use `nib/blob` + `nib/checkpoint` instead of Git if research
   workspaces are blob-only, or implement `executor.GitAdapter` when a repository is required.
5. Embed `run.NoopRunHooks` and override `BuildEvalContext`, `EvalReadyWorker`, `EvalAfterChain`,
   `EvalPlanOutputs` and any dynamic/merge hooks your DSL uses.
6. Choose a deployment shape:
   - **single process / tests:** local blob store, in-process registry, run/node actors and the fake
     dispatcher from `minimal_domain`;
   - **distributed:** `nib/daprhost` + `ProcessRegistryActor` + Dapr service invocation for the daemon
     and `server.NewDaprBackend` for the control plane. The SPI implementations do not change.
7. Expose the control plane with `nib/server` (and `nib/mcpserver` if you need MCP). Product-only
   routes are mounted through the server's extension hooks.

## Verification

```bash
gofmt -w nib/...
go test ./nib/... -count=1
go test ./nib/examples/minimal_domain/... -v -count=1
go run ./cmd/nibboundary ./nib/...
go run ./scripts/check-go-quality.go
```
