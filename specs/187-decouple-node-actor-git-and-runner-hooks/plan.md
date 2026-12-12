# Implementation Plan — Slice 187

## Technical Context

- Module: `github.com/lonegunmanb/sofa`
- Moved packages: `internal/actor/mcpjournal` → `nib/actor/mcpjournal`,
  `internal/actor/config` → `nib/actor/config`
- Transitional facades: `internal/actor/config`, `internal/actor/mcpjournal`
- New packages: `internal/actor/node/sofahooks` (seam host implementation)
- New substrate surface: `internal/actor/node/node_domain.go`
- Dependencies of the moved packages: `nib/daprhost`, `nib/plan`, `nib/protocol`,
  `nib/mcp`, `nib/blob`, `nib/session`, `nib/tool/runtime`, `nib/sandbox/spec`,
  `nib/harness/spec`, `nib/provider`, `internal/session`-free module deps only
- Verification: targeted node/run/server/cli suites, `go run ./cmd/nibboundary ./nib/...`,
  and `go run ./scripts/check-go-quality.go`

## Constitution Check

- **I. Spec-First**: this directory holds `spec.md`, `plan.md`, `tasks.md`; every task is
  ticked after verification.
- **II. TDD**: existing `node`, `run`, `server`, `cli` suites are the safety net. They were
  compiled against the new seams first (red), then repaired type-by-type until green.
- **III. Pure Core & Boundaries**: `nib/actor/config` and `nib/actor/mcpjournal` depend only
  on nib/leaf packages; package `node` depends only on the opaque seam types it declares.
  Git/worker-spec knowledge lives in the `sofahooks` adapter outside the future `nib` move.
- **IV. Runtime Enforcement**: no prompt-level or schema-level shortcut was introduced; the
  hooks perform the same SHA, protected-ref, ownership and publish validation as before.
- **V. Single-Node & Distributed Parity**: both paths keep using the same `NodeActor`; only
  the injected seams differ (real sofa hooks in production, nil defaults for a bare
  substrate).
- **VI. Surgical Sizing**: two helper package moves plus one intra-package decoupling and
  its wiring; actors, merge, `web/**` and unrelated packages untouched.

## Design Decisions

1. **Move implementations verbatim, rewrite imports only.** `actor.go`, `types.go`,
   `client.go`, plan/vars refs and their tests moved into `nib/actor/*`; only package
   clauses and import paths changed.
2. **Keep real aliases in `internal/`.** `internal/actor/config/alias_nib.go` and
   `internal/actor/mcpjournal/alias_nib.go` re-export every historical type with
   `type X = nibpkg.X`, plus constants, error/var forwards and forwarding functions, so all
   current callers compile unchanged until slice 191.
3. **Break the `internal/worker/spec` dependency with a data projection, not an interface.**
   `nib/actor/config` gained `WorkerResourceRefs`, `QCResourceRefs`,
   `WorkerConfigResourceAddresses` and `CtyResourceAddress`; `internal/worker/spec` gained
   `(*Config).ResourceRefs()` to fill that projection. Behaviour of credential resolution is
   identical because the projection carries the same `cty.Value` references.
4. **`CheckpointRef`/`NodeHooks` exactly as design §4.3.** Field names (`revision`,
   `workspace_ref`, `blob_keys`, `domain_payload`) and the four hook methods match the
   frozen design; the 187 blueprint's `DomainMeta` is the `DomainPayload` field.
5. **Add a `NodeDomain` seam next to `NodeHooks`.** The four hook methods cannot express ref
   naming, ref kind/ownership, repo normalization, plan emptiness, prompt sensitivity, host
   sandbox demand, scheduler demand, tolerations and the config/session summary projection.
   `NodeDomain` (14 methods) carries those, so slice 188 can move `internal/actor/node` into
   `nib/` without dragging `internal/git`, `internal/worker/spec` or `internal/spec` along.
6. **Both seams default to nil implementations.** `nilNodeHooks` accepts everything and
   forwards the opaque plan; `nilNodeDomain` normalizes with `strings.TrimSpace` and rejects
   ownership resolution. This keeps a bare substrate usable and keeps import-direction
   honest (package `node` never imports `sofahooks`).
7. **sofa implementation lives in `internal/actor/node/sofahooks`.** It is the only place
   that still imports `internal/git` and `internal/worker/spec`, and it is wire-compatible:
   `mapRefErr` maps `git.Err*` onto the node sentinels with byte-identical texts and onto the
   historical wire codes (`INVALID_BASE_SHA`, `PROTECTED_SOURCE_BRANCH`,
   `BRANCH_OWNERSHIP_CONFLICT`, `INVALID_INPUT`).
8. **`Worker` becomes `json.RawMessage` with the same JSON key.** `internal/actor/run` keeps
   the typed `workerspec.Config` and marshals once (`run: encode worker config`); the node
   actor persists and forwards the bytes untouched. `cty` marks never survived the Dapr
   boundary anyway, so the pre-existing `system_prompt_sensitive`/`prompt_sensitive` flags are
   now carried explicitly: the domain reports them when it can see marks and the dispatch
   merge also ORs in the caller-supplied flags.
9. **`NodeDomain.ClassifyError` keeps host error codes lossless.** A raw `git` error returned
   by the injected run notifier is still classified into the same wire code, so
   `RegisterWorkBranch` responses are unchanged.
10. **Config/session summary builders moved to `sofahooks`.** `internal/actor/node` now only
    declares the DTOs; `internal/server/node_config.go` calls
    `sofahooks.BuildWorkerConfigSummary`.
11. **Composition-root wiring only.** `internal/cli/server_cmd.go` and
    `internal/cli/worker_cmd.go` construct `node.Options{Hooks: sofahooks.New(), Domain:
    sofahooks.New()}` and `remoteCP.WithDomain(sofahooks.New())`; no actor business logic was
    touched.

## Blast Radius

| Area | Risk | Mitigation |
| --- | --- | --- |
| `NodeActor` state machine | High | No edits to state transitions; whole node suite re-run green |
| Wire DTOs (`worker` field, error codes) | High | Same JSON keys, same code strings, same message texts |
| Branch ownership / protected refs | High | `sofahooks` reproduces `git.NormalizeBranchName`, `git.OwnedRef`, `git.Err*` texts |
| Prompt sensitivity projection | Medium | Flags carried explicitly on the request/dispatch and OR-ed in the merge |
| `nib/` import boundary | High | `nibboundary`, `go list -deps` assertions |
| `internal/worker/spec` credential refs | Medium | `ResourceRefs()` projection with identical `cty.Value`s; run/server tests green |

## Verification

- `go build ./...`, `go vet ./...`, `go vet -tags integration ./...`
- `go test ./... -count=1`
- `go list -f '{{join .Imports "\n"}}' ./internal/actor/node | grep -E 'internal/(git|worker/runner|worker/spec)$'` → empty
- `go run ./cmd/nibboundary ./nib/...`
- `go run ./scripts/check-go-quality.go`
