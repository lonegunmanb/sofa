# Implementation Plan — 075d

## Technical context

- **Language**: Go 1.25 (`go.mod` module `github.com/lonegunmanb/sofa`).
- **Primary packages touched**:
  - `internal/actor/run` — `types.go` (persisted override + request/response DTOs), `run_actor.go`
    (override-aware dispatch, env-key recompute, scrub list).
  - `internal/server` — `server.go` (routes, `BranchAnchorer` in `Config`, archive cache fields),
    `diverge_handlers.go` (new), `diverge_test.go` (new).
  - `internal/cli` — `diverge_cmd.go` (new), `command.go` (registration), `client.go` (client
    methods), `cli_diverge_test.go` (new), `server_cmd.go` (wiring only).
- **Upstream libraries**: `golden` (HCL decode inside `internal/diverge`), `chi`, `dapr/go-sdk`,
  `golang.org/x/sync/errgroup`, `github.com/google/uuid`.
- **No new dependency** is introduced; `errgroup` and `uuid` are already in `go.mod`.

## Boundaries (dependency inversion)

- The control plane must not import `internal/git` for transport details inside handlers. A narrow
  interface is injected instead:

  ```go
  // BranchAnchorer publishes run-owned branch anchors in one batch per repository.
  type BranchAnchorer interface {
      AnchorBranchesAtCommits(ctx context.Context, repoURL string, specs []git.BranchAnchorSpec, auth git.AuthConfig) error
  }
  ```

  Implemented by `*git.CLIAdapter` which already exposes exactly this method. `nil` (dev/test
  wiring) → `503 Service Unavailable`, never a panic.
- Blob I/O and Git I/O never run while holding the archive-cache mutex (mirrors the `planVars`
  cache locking rules).

## Architecture decisions

1. **Override storage** — `PersistedNodeOverride{OverlayHCL, Mode, MergedHCL}` is persisted on
   `persistedRunState.NodeOverrides`. The overlay is the operator input (auditable, replayable); the
   merged HCL is the audited effective source actually decoded at dispatch. Overrides are applied
   *at dispatch*, not at plan time, so a persisted run keeps a single immutable plan archive.
2. **Dispatch-time application** — `prepareWorkerDispatchLocked` gains an optional effective-config
   hook. Worker, `dynamic_worker` (per-instance) and `merge` evaluation all resolve their typed
   config through one helper `applyNodeOverrideLocked(...)`, which calls
   `diverge.ApplyHCLOverride` with `OriginalHCL = plannedNode.Origin.Source`.
3. **Env-key recompute** — `RequiredEnvKeys` becomes the union of the plan-derived refs and the refs
   reachable from the *effective* config (switched `sandbox`/`harness`/`model_provider` addresses,
   plus added `tool_ids`/`mcp_tool_ids`/`mcp_resource_ids`/`terminate_tool_id`/`tool_uses` resolved
   against the plan's tool and MCP nodes).
4. **Archive cache** — a bounded `planArchiveCache` keyed by `planCacheKey(state)` stores only the
   immutable `*plan.Plan` (filesystem-free); the extraction directory is removed before caching.
   `POST` (a one-shot action) downloads its own copy.
5. **`work_head`** — projected from the node summary `CommitSHA`, else the latest
   `checkpoint.CheckpointRecord.CommitSHA` from `Backend.GetNodeState`. `false` when absent or equal
   to the node baseline with no checkpoints.
6. **Clone** — `errgroup.SetLimit(8)` copies artifacts + winning-round logs with a mutex-protected
   result map; banner anchors are grouped by `repo_url` and pushed once per repository; ledger
   entries mirror the pushed refs so `DeleteRun` can clean the child.

## Constitution Check

| Principle | Verdict | Evidence |
|---|---|---|
| I — Spec-first, no code without spec | PASS | `spec.md`, `plan.md`, `research.md`, `data-model.md`, `contracts/`, `quickstart.md`, `tasks.md` land before production code. |
| II — Surgical, no unrelated refactors | PASS | Only additive DTO fields (`NodeRunSummary.BaseSHA`, `GetRunStateResp.NodeOverrides`) plus the new files; no reformatting. |
| III — Tests never optional, RED first | PASS | Every story has failing tests captured in `tasks.md` before implementation. |
| IV — Two-tier testing | PASS | Tier 1 only: `memBackend` fake, local blob store, fake git adapter/anchorer. No real remote required. |
| V — Ecosystem reuse, no golden re-implementation | PASS | HCL decode/merge stays entirely inside `internal/diverge`/`golden`. |
| VI — Investigate before deciding | PASS | Blueprint + `internal/diverge`, `run_actor`, `git`, `server`, `cli` inspected before scoping (see `research.md`). |
| Runtime safety invariants | PASS | Epoch fencing untouched; no LLM prompt enforces the host-sandbox gate; branch ownership registered through the existing ledger contract. |

## Complexity tracking

| Extra file beyond the blueprint's 5 core locations | Why |
|---|---|
| `internal/cli/client.go` | The blueprint explicitly requires `getNodeHCL`/`divergeRun` there. |
| `internal/cli/server_cmd.go` | Blueprint §3.1 requires wiring `git.NewCLIAdapter` into both server config paths. |
| `internal/cli/command.go` | The tree actually registers subcommands here (the blueprint calls it `root.go`). |
| Additive fields in `internal/actor/run/types.go` | `NodeRunSummary` / `GetRunStateResp` are the only control-plane projections the server can read; without `BaseSHA` and `NodeOverrides` the endpoints cannot satisfy the frozen wire contract. |
