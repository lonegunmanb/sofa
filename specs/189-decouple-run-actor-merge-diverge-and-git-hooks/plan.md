# Implementation Plan — Slice 189

## Technical Context

- Module: `github.com/lonegunmanb/sofa`
- New `nib` substrates: `nib/gitx`, `nib/actor/mergeapi`, `nib/hcloverride`
- Transitional facades (real aliases): `internal/git`, `internal/actor/merge/types.go`,
  `internal/diverge/types.go`
- New host seam: `internal/actor/run/hooks.go` (`RunHooks`, neutral DTOs, `NoopRunHooks`)
- New adapter package: `internal/sofaorchestrator` (`SofaRunHooks`, publication controller adapter)
- Unchanged product surfaces: `MergeActor`, `internal/diverge` merger, cooperative pause,
  `after` chains, `DeleteRun`, `web/**`, TLA+ specs
- Verification: `internal/actor/run/...`, `internal/server`, `internal/cli` suites,
  `go run ./cmd/nibboundary ./nib/...`, `go run ./scripts/check-go-quality.go`

## Constitution Check

- **I. Spec-First**: this directory holds `spec.md`, `plan.md`, `tasks.md`; every task is ticked
  after verification.
- **II. TDD**: the existing run/server/cli suites are the safety net and were re-run red → green at
  every step (build break, then `go test ./internal/actor/run/... -count=1`, then the wider suites).
- **III. Pure Core & Boundaries**: `nib/gitx`, `nib/actor/mergeapi` and `nib/hcloverride` depend only
  on `nib/brand`, module dependencies and the standard library; `internal/actor/run` keeps zero
  direct imports of the five forbidden packages.
- **IV. Runtime Enforcement**: no prompt or schema shortcut was introduced; branch ownership, merge
  targeting, publication confirmation and override diagnostics behave exactly as before.
- **V. Single-Node & Distributed Parity**: the only production wiring site,
  `internal/cli/server_cmd.go`, injects the same Git CLI adapter and the same publication controller
  through the new seam, so the Dapr paths are untouched.
- **VI. Surgical Sizing**: one intra-package decoupling plus three leaf package extractions and their
  wiring; no actor, scheduler, UI or build-contract change.

## Design Decisions

1. **Extract the substrate first, then the seam.** `nib/gitx`, `nib/actor/mergeapi` and
   `nib/hcloverride` were carved out of `internal/git`, `internal/actor/merge` and
   `internal/diverge`, leaving deprecated real aliases behind, so the orchestrator could be rewired
   onto nib types without any behaviour change.
2. **`RunHooks` keeps eight methods, not six.** The blueprint's six domain methods are declared
   verbatim; `NewGitAdapter` and `ApplyNodeOverride` were added because the orchestrator owned those
   two sofa-specific defaults directly (`git.NewCLIAdapter`, `diverge.ApplyHCLOverride`) and they
   must be supplied by the host to preserve behaviour.
3. **Opaque `any` payloads for host-owned values.** `NodeOverrideResult.Worker/Merge`,
   `NodeOverrideDynamicWorker.Config` and the `DynamicExpansion`/`AfterConfig` payloads carry
   host values the orchestrator never inspects. `SofaRunHooks` type-asserts them back to
   `workerspec.Config` / `*mergespec.Config`, mirroring the opaque-payload pattern slice 187 used for
   `json.RawMessage` worker plans.
4. **Branch naming is namespace-threaded, not global.** `run` holds one package-level
   `runBranchNamespaces = gitx.NamespacesFor(brand.DefaultSofa())` and passes it explicitly to
   `NewLedger`, `WorkBranchName`, `BaseBranchName`, `CandidateBranchName` and
   `EffectiveTargetBranch`. The produced names are byte-identical to the previous literals.
5. **The narrow merge client stays narrow.** `merge.ClientStub` is daemon/registry coupled, so
   `nib/actor/mergeapi.Client` exposes only the four RPCs `run` actually calls and keeps
   `Type() == "MergeActor"`, so the Dapr invocation shape is preserved.
6. **The adapter lives in `internal/sofaorchestrator`**, the blueprint's sanctioned alternative to
   `internal/actor/run/sofa_hooks.go`: putting it inside package `run` would re-introduce the very
   imports the slice removes. Slice 190 forwards `SofaRunHooks` from `internal/actor/run`.
7. **Publication vocabulary is neutralised in `run`.** `PublicationCandidate`, `PublicationResult`
   and `ErrStalePublicationCandidate` (`"publication: stale candidate"`) replaced the generated types;
   `internal/sofaorchestrator` owns the adapter and the error translation, so the stale-candidate
   branch in `advancePendingPublications` is unchanged.
8. **Default hooks are behaviour-preserving no-ops.** `NoopRunHooks` never claims a node, never
   expands a domain callback and never fabricates an override; a bare orchestrator therefore keeps
   the generic built-in path. Production and the run test harness inject `SofaRunHooks`.

## Files

| Operation | Path |
| --- | --- |
| Create | `nib/gitx/ledger.go` |
| Create | `nib/actor/mergeapi/types.go`, `nib/actor/mergeapi/client.go` |
| Create | `nib/hcloverride/types.go` |
| Create | `internal/actor/run/hooks.go` |
| Create | `internal/sofaorchestrator/hooks.go` |
| Modify | `internal/actor/run/{run_actor,types,publication,node_override,work_promotion,task_dispatcher,node_ref_bridge}.go` |
| Modify | `internal/git/ledger.go`, `internal/actor/merge/types.go`, `internal/diverge/types.go` |
| Modify | `internal/cli/server_cmd.go` |
| Modify | `internal/actor/run/{run_test,publication_fault_test}.go` |
