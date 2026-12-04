# Implementation Plan: server vars and run fork

**Feature Directory**: `specs/075-server-vars-and-run-fork-endpoints/`

**Blueprint**: `docs/stage6/075-server-vars-and-run-fork-endpoints.md`

## Constitution Check

| Principle | Check | Status |
|-----------|-------|--------|
| I. Spec-First Delivery | `spec.md`, `plan.md`, `research.md`, `data-model.md`, `contracts/`, `quickstart.md`, `tasks.md` authored before production code | PASS |
| II. Strict TDD | RED tests written first in `vars_fork_test.go`, `daemon_test.go`, run-actor test; observed failing before GREEN | PASS |
| III. Pure Core & Real-Dependency Boundaries | Handlers are thin; tests use `httptest` + in-memory `blob.LocalStore` + the existing `memBackend`; no containers, network or Dapr daemon | PASS |
| IV. Runtime Enforcement | Zero-hint redaction, fork isolation, preflight and host-sandbox gate are enforced in Go, not by UI/prompt convention | PASS |
| V. Single-Node & Distributed Parity | `Backend` adds four methods on both `daprBackend` and the test fake; the same HTTP surface serves both modes | PASS |
| VI. Research-First | `research.md` records 12 verified deltas; all HCL/variable evaluation is delegated to `golden`/`planner` | PASS |

No complexity exceptions required.

## Touched Files

| File | Change |
|------|--------|
| `internal/server/server.go` | register 5 routes; add bounded `planVars` cache fields |
| `internal/server/handlers.go` | `Backend` interface + `daprBackend` gain 4 `ConfigActor` var methods |
| `internal/server/vars_handlers.go` | new: handlers, cache, projection, fork compile/merge helpers |
| `internal/server/vars_fork_test.go` | new: end-to-end REST tests |
| `internal/actor/node/types.go` | `SensitiveVarValues` on `DispatchSpec` and `StartOrResumeReq` |
| `internal/actor/node/actor.go` | clone/merge/forward `SensitiveVarValues` |
| `internal/actor/run/run_actor.go` | fill `SensitiveVarValues` in `prepareWorkerDispatchLocked` |
| `internal/worker/daemon/daemon.go` | `SecretValues` on `StartNodeRequest`; redactor value seam |
| `internal/worker/daemon/daemon_test.go` | redaction test |
| `internal/actor/run/run_actor_test.go` | snapshot extraction test |

Forbidden and untouched: `internal/plan/**`, `internal/planner/**`, `internal/actor/config/**`,
`internal/cli/**`, `web/**`, `docs/**`, `go.mod`, `go.sum`.

## Server Route Block

```go
authed.Get("/vars", s.handleListVars)
authed.Put("/vars", s.handleUpsertVars)
authed.Delete("/vars/{name}", s.handleDeleteVar)
authed.Get("/runs/{run_id}/vars", s.handleGetRunVars)
authed.Post("/runs/{run_id}/fork", s.handleForkRun)
```

## Backend Extension

```go
ListVars(ctx, *config.ListVarsReq) (*config.ListVarsResp, error)
UpsertVars(ctx, *config.UpsertVarsReq) (*config.UpsertVarsResp, error)
DeleteVar(ctx, *config.DeleteVarReq) (*config.DeleteVarResp, error)
ResolveVarsForPlan(ctx, *config.ResolveVarsForPlanReq) (*config.ResolveVarsForPlanResp, error)
```

`daprBackend` delegates to `config.NewClientStub(c)` and translates errors with
`translateConfigError`, exactly like the existing `UpsertConfig` / `DeleteConfig` / `ListConfig`.

## Archive Cache

`Server` gains, mirroring `sessionRuntimeMu` style:

```go
planVarsMu      sync.Mutex
planVarsEntries map[string]planVarsEntry
planVarsOrder   []string
```

`planVarsEntry` holds `[]planner.VariableSchema`, the compiled `var` snapshot as
`map[string]json.RawMessage`, and the set of snapshot names carrying a deep sensitivity mark.
Hard cap `planVarsCacheLimit = 128` with FIFO eviction. Lookups and stores are short critical
sections; download, `LoadArchive`, `ScanVariableSchemas` and the compile all run outside the lock.
Every extract directory is `defer os.RemoveAll`'d and no file handle is retained.

## `/runs/{run_id}/vars` Projection

1. `GetRunState` (404 when absent) → `Namespace`, `PlanBlobKey`, `PlanSHA256`.
2. Cache key = `PlanSHA256`, else `PlanBlobKey`; serve from memory when present.
3. On miss download the blob into a private temp dir, `plan.LoadArchive`, then
   `planner.ScanVariableSchemas(ctx, loaded.ConfigDir)` and snapshot `Plan.Context()["var"]`.
4. `Backend.ResolveVarsForPlan{Namespace, RunID}` for `Values`, `SensitiveNames`, `SourceScopes`.
5. Schema spine → `RunVariableItemView`; then index-only custom entries.
6. Zero-clue OR-rule; `source_scope` precedence snapshot → stored tier → `hcl_default` → `unset`.

## Fork Pipeline

1. `GetRunState` (404) and load/extract the archive.
2. `persist_scope` `namespace|global`: classify sensitivity, `Backend.UpsertVars`
   (`ErrKindConflict` → 409, invalid → 400). Never persist run scope.
3. Merge base `ResolveVarsForPlan{Namespace: targetNS}` with empty `RunID`; restore original snapshot
   values that are still absent; overlay request `vars` then `new_custom`.
4. Write `0600` `fork.auto.sofavars.json` into a private temp var dir (golden auto-loads
   `*.auto.sofavars.json` from `VarConfigDir`).
5. `hclconfig.LoadDirectoryContext` → `NewSofaConfig` (`IgnoreUnknownVariables: true`,
   `BundlePath: "config"`, guarded `ModulesDirectory`) → `Init` → `RunPlan` → `ExportPlan` →
   `plan.SaveArchive`.
6. Compile failures → `422` with scrubbed text; host sandbox outside `DevMode` → `422`.
7. Preflight with the new run ID; upload `runs/<new>/plan/plan.sofaplan`; `StartRun` with
   `s.cfg.RunDefaults`; `201`; delete the blob if `StartRun` fails.

## Redaction Seam

- `RunActor.prepareWorkerDispatchLocked` walks `loaded.Plan.Context()["var"]` recursively over
  objects/maps/lists/sets/tuples, `UnmarkDeep()`s, and collects every string leaf with
  `corespec.IsSensitive` into `SensitiveVarValues`.
- `NodeActor` copies it through `DispatchSpec` into `daemon.StartNodeRequest.SecretValues`.
- `buildRequestRedactor` gains a values parameter appended to `redact.New`; the node log pipeline and
  the persisted metadata scrubber reuse the same redactor. Values are never added to `ResolvedEnv`.

## Verification

`gofmt -l .`, `go vet ./...`, `go test ./... -count=1`, and the targeted packages
`internal/server`, `internal/actor/run`, `internal/actor/node`, `internal/worker/daemon`.
