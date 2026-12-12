# Tasks — Slice 187

## Phase 1 — Investigation

- [x] T001 Read `docs/stage12/README.md`, `docs/stage12/nib-substrate-extraction-design.md` (especially §4.3) and the slice 187 blueprint.
- [x] T002 Audit every import of `internal/actor/mcpjournal` and `internal/actor/config` and classify it as nib-movable, domain-neutral data, or sofa-only.
- [x] T003 Audit every `internal/git`, `internal/worker/runner` and `internal/worker/spec` reference inside `internal/actor/node` and group it by seam (start validation, checkpoint validation, publish validation, ref naming/ownership, plan projection, error mapping).
- [x] T004 Confirm the worker-plan JSON codec drops `cty` marks, so opaque bytes preserve the stored state.
- [x] T005 Record the forbidden areas: `internal/actor/node` must not move to `nib/` in this slice; `web/**`, `MergeActor` and TLA+ contracts are off limits.

## Phase 2 — Move `nib/actor/mcpjournal`

- [x] T006 Move `actor.go`, `client.go`, `types.go` and the unit test into `nib/actor/mcpjournal`, rewriting imports only.
- [x] T007 Add `internal/actor/mcpjournal/alias_nib.go` with `type X = nibjournal.X` aliases, constant/var forwards and forwarding functions.

## Phase 3 — Move `nib/actor/config`

- [x] T008 Move `actor.go`, `types.go`, `vars_actor.go`, `vars_types.go`, `plan_refs.go` and tests into `nib/actor/config`, rewriting `internal/daprhost`/`internal/plan` to `nib/daprhost`/`nib/plan`.
- [x] T009 Add domain-neutral `WorkerResourceRefs`/`QCResourceRefs`/`WorkerConfigResourceAddresses`/`CtyResourceAddress` in `nib/actor/config/worker_refs.go` and delete the `internal/worker/spec` dependency.
- [x] T010 Add `(*workerspec.Config).ResourceRefs()` in `internal/worker/spec/resource_refs.go` and switch the node-override and diverge callers to it.
- [x] T011 Add `internal/actor/config/alias_nib.go` with real aliases, constant/var forwards and forwarding functions.

## Phase 4 — Opaque node seams

- [x] T012 Create `internal/actor/node/node_domain.go`: `RefKind`, `SourceRef`, `RefEntry`, sentinels and wire codes, `DomainError`, `RefRegistration`, `CheckpointRef`, `StartNodeRequest`, `NodeState`, `PublishPayload`, `NodeHooks`, `NodeDomain`, `nilNodeHooks`, `nilNodeDomain`.
- [x] T013 Switch `DispatchSpec.Worker`/`StartOrResumeReq.Worker` to `json.RawMessage` (`json:"worker"`) and `git.BranchEntry`/`git.SourceRef`/`git.BranchKind`/`runner.AuthConfig` to their node-local equivalents.
- [x] T014 Route `ValidateStart`, `ValidateCheckpoint`/`ValidatePublish` (`CheckpointRef`) and `BuildStartDomainPayload` through `a.hooks` in `actor.go`.
- [x] T015 Route ref naming/ownership, repo normalization, plan emptiness, prompt sensitivity, host sandbox demand, scheduler demand, tolerations and the config/session summaries through `a.domain`.
- [x] T016 Reduce `internal/actor/node/config_summary.go` to DTO declarations and rewrite `control_plane_client.go` against `NodeDomain` with `WithDomain`.
- [x] T017 Add `NodeDomain.ClassifyError` so a raw host error from the injected run notifier keeps its historical wire error code.

## Phase 5 — sofa adapter

- [x] T018 Implement `internal/actor/node/sofahooks.Hooks` for both seams, including `mapRefErr`, `toGitKind`, `decodePlan`, `WorkerPlanEmpty`, `PromptSensitive`, `RequiresHostSandbox`, `SandboxDemand`, `Tolerations`, `WorkerConfigSummary` and `SessionSummaries`.
- [x] T019 Move the summary builders into `internal/actor/node/sofahooks/config_summary.go` with identical redaction rules.
- [x] T020 Wire `node.Options{Hooks: sofahooks.New(), Domain: sofahooks.New()}`, `remoteCP.WithDomain(sofahooks.New())` and `sofahooks.BuildWorkerConfigSummary` in `internal/cli/server_cmd.go`, `internal/cli/worker_cmd.go` and `internal/server/node_config.go`.
- [x] T021 Marshal the typed worker config once in `internal/actor/run/run_actor.go` and convert branch snapshots through `internal/actor/run/node_ref_bridge.go`.

## Phase 6 — Test repair (red → green)

- [x] T022 Repair the node unit suite for the new seams: `node.RefEntry`/`node.RefKind*` literals, `node.SourceRef` protected sources, `workerPlan`/`mustWorkerPlan` helpers for `json.RawMessage` worker plans, and explicit `req.PromptSensitive`.
- [x] T023 Repair the run suite for `[]node.RefEntry` snapshots, `git.BranchKind` casts on the Run-owned ledger, and a `decodeWorkerPlan` helper.
- [x] T024 Add the sofa seams to every `node.NewNodeActor(node.Options{...})` construction site in node/run/server unit and integration tests.
- [x] T025 Keep the package-internal `device_passthrough_internal_test.go` hook-free to avoid an import cycle with `sofahooks`.

## Phase 7 — Verification

- [x] T026 `go build ./...` green.
- [x] T027 `go vet ./...` and `go vet -tags integration ./...` green.
- [x] T028 `go test ./... -count=1` green.
- [x] T029 `go list -f '{{join .Imports "\n"}}' ./internal/actor/node` proves no `internal/git`, `internal/worker/runner`, `internal/worker/spec` import.
- [x] T030 `go list -deps ./nib/actor/config ./nib/actor/mcpjournal` proves zero `sofa/internal|cmd|tools` package.
- [x] T031 `go run ./cmd/nibboundary ./nib/...` with zero warnings.
- [x] T032 `go run ./scripts/check-go-quality.go` exits 0.
- [x] T033 Write `/.sofa/artifacts/summary.md` with factual verification evidence.
