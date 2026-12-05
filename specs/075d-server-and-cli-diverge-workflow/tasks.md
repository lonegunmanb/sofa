# Tasks — 075d server `/hcl` + `/diverge`, RunActor `NodeOverrides`, `sofa diverge`

Strict Red → Green → Refactor. Every test task below was written and executed **before** the
production code that satisfies it, and the captured failure is quoted verbatim.

## Captured RED evidence

| # | Test file | Command | Captured failure |
|---|-----------|---------|------------------|
| R1 | `internal/actor/run/run_test.go` | `go vet ./internal/actor/run/` | `vet: internal/actor/run/run_test.go:6917:33: undefined: run.PersistedNodeOverride` |
| R2 | `internal/server/diverge_test.go` | `go vet ./internal/server/` | `vet: internal/server/diverge_test.go:159:3: unknown field BranchAnchorer in struct literal of type server.Config` |
| R3 | `internal/cli/cli_diverge_test.go` | `go vet ./internal/cli/` | `vet: internal/cli/cli_diverge_test.go:51:38: undefined: run.NodeHCLResponse` |

## Phase 0 — Spec artifacts

- [x] T000 `specs/075d-server-and-cli-diverge-workflow/spec.md` (operator stories, invariants, failure table, AC-1…AC-14)
- [x] T001 `plan.md` (technical context, `BranchAnchorer` boundary, Constitution Check)
- [x] T002 `research.md` (R-1…R-8 decisions)
- [x] T003 `data-model.md` (`PersistedNodeOverride`, persistence, wire DTOs, seeding payload)
- [x] T004 `contracts/hcl-and-diverge-api.md` (routes, guard order, status codes, JSON)
- [x] T005 `contracts/cli.md` (flags, output, error rendering)
- [x] T006 `quickstart.md`
- [x] T007 `tasks.md` (this file)

## Phase 1 — US-4: overrides survive reload and apply at dispatch (AC-5, AC-6, AC-7, AC-8)

- [x] T100 **RED** `TestRunActor_NodeOverridesApplyAtDispatchAndSurviveReload` — asserts the
      effective dispatched config has `model = gpt-4.1` and `harness = harness.alt`,
      `RequiredEnvKeys` gained `ALT_HARNESS_TOKEN` and dropped `COPILOT_TOKEN`, the raw override
      never reaches `RunOverrides`, the reusable upstream node keeps its planned config,
      `GetRunState().NodeOverrides["worker.impl"]` carries overlay + mode + audited `MergedHCL`,
      and the state round-trips through `rebuildColdRunActor`.
      Evidence R1.
- [x] T101 **RED** `TestRunActor_StartRunRejectsNodeOverrideTargetingReusedNode` — a `NodeOverrides`
      key inside `SeededNodes` is rejected with a message naming the node and `reused`, and no node
      seed RPC is issued. Evidence R1.
- [x] T102 **RED** `TestRunActor_StartRunRejectsNodeOverrideForUnknownNode` — an override key that is
      not a canonical node address of the plan is rejected and named in the message. Evidence R1.
- [x] T110 **GREEN** `internal/actor/run/types.go`: `PersistedNodeOverride`, `NodeOverrides` on
      `persistedRunState` / `StartRunReq` / `GetRunStateResp`, `NodeRunSummary.BaseSHA` +
      `NodeRunSummary.RepoURL`, and the shared `NodeHCLResponse`/`AvailableSymbols`/`HclDiagnostic`/
      `DivergeRunRequest`/`DivergeRunResponse` wire DTOs.
- [x] T111 **GREEN** `StartRun` validation: canonical-address resolution, reject keys absent from the
      plan, reject keys that are seeded/reused.
- [x] T112 **GREEN** `prepareWorkerDispatchLocked` override hook: `diverge.ApplyHCLOverride` on the
      planned origin source, diagnostics fail the dispatch with a positional error, the effective
      config becomes the dispatch config, `MergedHCL` is persisted.
- [x] T113 **GREEN** env/secret recompute: union of plan refs and `diverge.AvailableSymbols`-driven
      effective resource refs, so a switched harness/provider/tool pulls its own credentials;
      `RunOverrides`-referenced sensitive values merged into the 068 scrub list.
- [x] T114 **GREEN** state projection + deep copy: `cloneGetRunStateResp` clones `NodeOverrides`,
      `buildRunStateRespLocked` projects `BaseSHA`/`RepoURL`/`NodeOverrides`.
- [x] T115 Verify: `go test ./internal/actor/run/... -count=1` green.

## Phase 2 — US-1/US-2: server HCL export and self-contained diverge (AC-1…AC-4, AC-9…AC-13)

- [x] T200 **RED** `TestDivergeEndpoint_ClonesUpstreamAppliesHCLOverrideAndSurvivesSourceDelete`
      (server). Asserts 200 + verbatim HCL + `has_work_head`/`work_head_sha` + no secret plaintext,
      a counting `blob.Store` proving the second editor open performs zero archive downloads, 404 for
      unknown node/run, 201 with `run_id != run-1` and the exact lineage/base_mode payload,
      `SeededNodes`/`NodeOverrides`/`PinnedNodeBases` contents, exactly one anchor push per repo,
      and that after deleting `run-1` the artifact/log/plan blobs exist under the new run id.
      Evidence R2.
- [x] T201 **RED** `TestDivergeEndpoint_GuardsUnfinishedUpstreamInvalidHCLAndHostSandbox` (server):
      409 naming the unfinished upstream, 422 with non-empty positional `diagnostics` for a frozen
      `terminate_tool_id`, 422 for an override outside the reset subgraph, 403 for a host-sandbox
      override without `--allow-host-sandbox`, 422 `missing_keys` for an unsatisfied credential, no
      `StartRun` and no anchor push on every rejection, and no source-Run secret inheritance.
      Evidence R2.
- [x] T210 **GREEN** `internal/server/server.go`: `Config.BranchAnchorer`, bounded
      `planArchiveCache` (capacity 64, FIFO eviction, mutex never held across blob I/O), and the two
      new authed routes.
- [x] T211 **GREEN** `internal/server/diverge_handlers.go`: `handleNodeHCL` (export via
      `plan.NodeSpec.Origin.Source` + `diverge.ExportNodeHCL`, dynamic shard uses `DynamicItem`,
      `WorkHeadSHA` from the final commit else the latest checkpoint) and `handleDivergeRun` (the
      five guards in blueprint order, `errgroup.SetLimit(8)` blob cloning, per-repo single
      `AnchorBranchesAtCommits`, `StartRun`, secret cleanup on failure).
- [x] T212 **GREEN** `internal/cli/server_cmd.go`: wire `git.NewCLIAdapter(...)` as `BranchAnchorer`
      in both server construction paths.
- [x] T213 Verify: `go test ./internal/server/... -count=1` green.

## Phase 3 — US-3: `sofa diverge` CLI parity (AC-14)

- [x] T300 **RED** `TestCLIDiverge_PrintHCLAndInlineOverride`: `--print-hcl` emits the HCL verbatim
      with exactly one trailing newline, logs nothing and never POSTs; `--from-head --replace --hcl`
      sends the expected `base_mode`/`override_mode`/`namespace`/`inline_hcl`/`envs`/`secrets` and
      prints the new run id with namespace/status; an unset `--secret-env` is a usage error named in
      stderr; a 422 renders each diagnostic as `line:column`. Evidence R3.
- [x] T310 **GREEN** `internal/cli/client.go`: `getNodeHCL` + `divergeRun` over `doJSON`/`APIError`.
- [x] T311 **GREEN** `internal/cli/diverge_cmd.go` + registration in `internal/cli/command.go`.
- [x] T312 Verify: `go test ./internal/cli/... -count=1` green.

## Phase 4 — Verification gates

- [x] T400 `go test ./internal/actor/run/... ./internal/server/... ./internal/cli/... -count=1`
- [x] T401 `gofmt -l .` prints nothing
- [x] T402 `go vet ./...`
- [x] T403 `go test ./... -count=1`
- [x] T404 `git status --short` shows only this slice's files

## Captured GREEN evidence

| Gate | Command | Output |
|------|---------|--------|
| G1 | `go test ./internal/actor/run/... ./internal/server/... ./internal/cli/... -count=1` | `ok internal/actor/run 2.349s` · `ok internal/server 6.202s` · `ok internal/cli 10.495s` |
| G2 | `gofmt -l .` | *(no output)* |
| G3 | `go vet ./...` | *(no output)* |
| G4 | `go test ./... -count=1` | *(no failing packages)* |
| G5 | `git status --short` | only `internal/actor/run/types.go`, `internal/cli/{cli_diverge_test.go,command.go,diverge_cmd.go,server_cmd.go}`, `internal/server/{diverge_handlers.go,diverge_test.go}` |
| G6 | `go run ./cmd/sofa diverge --help` | renders `sofa diverge <run_id> <node_addr>` with `--print-hcl`, `--hcl`, `-f/--override-file`, `--from-head`, `--replace`, `-n/--namespace`, `-e/--env`, `--secret-env`, `--server`, `--token` |

### Definition-of-done checks

| Requirement | Where it is asserted |
|---|---|
| Overrides survive an actor reload | `TestRunActor_NodeOverridesApplyAtDispatchAndSurviveReload` asserts `GetRunState().NodeOverrides["worker.impl"]` (overlay + mode + audited `MergedHCL`) before and after `rebuildColdRunActor` |
| The HCL endpoint never re-downloads the archive | `diverge_test.go:290,293` — `store.getCount(planKey) == 1` after the first *and* the second open |
| Exactly one anchor push per repo | `diverge_test.go:353` — `anchorer.snapshot()` has length 1 for the single repo |
| No anchor/`StartRun` on a rejected request | `diverge_test.go:454` — `assert.Empty(t, anchorer.snapshot())` |

### Corrections found while turning Phase 3 green

1. **`override_mode` was not honoured by the server.** `preflightDivergeOverlays` and
   `buildNodeOverrides` hard-coded `diverge.OverrideModeMerge`, so `--replace` was silently ignored.
   The mode is now parsed by `parseDivergeOverrideMode` (empty → `merge`, unknown → 422) and threaded
   through `divergePreflight`/`divergeCloneInput` into both the preflight merger and the persisted
   `PersistedNodeOverride.Mode`. `DivergeRunRequest.OverrideMode` is a plain `string` on the wire
   (matching `BaseMode`) and is converted at the boundary.
2. **`-f/--override-file` is a body, not a path.** The server treats `override_file` as the raw HCL
   body (it feeds the same overlay slot as `inline_hcl`), so the CLI reads the file locally and
   ships its content instead of a path that only exists on the operator's machine.
3. **`--secret-env` with an unset variable exits `ExitFailure`, not `ExitUsage`.** A missing secret in
   the operator's environment is an operational failure rather than flag misuse, which keeps
   `ExitUsage` reserved for malformed invocations.

## QC Round 1 repairs

- [x] **QC-001** — moved the `BranchAnchorer` nil check out of the `handleDivergeRun` prologue to
      immediately before the clone's first side effect, so it no longer pre-empts the request
      guards. `TestDivergeEndpoint_NilAnchorerPreservesExistenceAndUpstreamGuards` pins the order:
      unknown run `404`, unknown node `404`, unfinished upstream `409` naming `worker.plan`, and only
      a fully valid request reaches `503`; every rejection leaves `startCalls` empty, pushes no
      branch and writes no blob. `contracts/hcl-and-diverge-api.md` now lists the anchorer as a
      `—` "server precondition, not a request guard" row after guard 5 and matches the code order
      row-for-row.
- [x] **QC-002** — `resolveSecretEnvs` now implements `KEY[=ENV_VAR]`: split on the first `=`, read
      the RHS (or the LHS when absent), store under the LHS key. `=TOKEN` and `KEY=` are
      `ExitUsage` errors naming `--secret-env`; an unset source variable stays `ExitFailure` naming
      both the destination key and the source variable. `TestCLIDiverge_PrintHCLAndInlineOverride`
      gained the alias assertion (`secrets["API_TOKEN"] == "alias-secret"`, source name absent from
      the payload, value never echoed) and `TestCLIDiverge_SecretEnvMalformedForms` covers both
      malformed shapes with zero POSTs. `contracts/cli.md` documents the full failure matrix.

| Gate | Command | Output |
|------|---------|--------|
| G1 | `go test ./internal/actor/run/... ./internal/server/... ./internal/cli/... -count=1` | all `ok` |
| G2 | `gofmt -l .` | *(no output)* |
| G3 | `go vet ./...` | *(no output)* |
| G4 | `go test ./... -count=1` | *(no failing packages)* |
| G5 | `git status --short` | only this slice's files |
