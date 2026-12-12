# Feature Specification — Slice 187: Decouple `NodeActor` from Git and Runner Hooks

## Summary

Sink two small, independent control-plane helper packages into `nib/actor/` and finish
the pure decoupling of `internal/actor/node` from sofa-specific Git, worker-runner and
worker-spec packages:

- `internal/actor/mcpjournal` → `nib/actor/mcpjournal`
- `internal/actor/config` → `nib/actor/config`
- `internal/actor/node` gains the opaque `CheckpointRef`/`NodeHooks` seam from
  `docs/stage12/nib-substrate-extraction-design.md` §4.3 plus a sofa-specific
  `NodeDomain` seam implemented by `internal/actor/node/sofahooks.Hooks`.

This is a structural-only slice. `internal/actor/node` is **not** moved into `nib/`
(reserved for slice 188). `web/**`, `MergeActor` business semantics, the TLA+ actor
contracts and every REST/WS/MCP/CLI JSON payload stay byte-for-byte compatible.

## Requirements

- **FR-001**: `nib/actor/mcpjournal` and `nib/actor/config` host the full implementations
  and unit tests of `MCPEventJournalActor` and of the configuration/secrets actors.
- **FR-002**: Every import of `nib/actor/config` and `nib/actor/mcpjournal` (including
  tests) resolves to `nib/...`, module dependencies, or the standard library. No
  `sofa/internal`, `sofa/cmd`, or `sofa/tools` import is permitted.
- **FR-003**: `internal/actor/config` and `internal/actor/mcpjournal` remain as
  transitional facades of **real** type aliases (`type X = nibpkg.X`), constant/var
  re-exports and forwarding functions. No `type X nibpkg.X` is allowed anywhere.
- **FR-004**: `nib/actor/config` carries a domain-neutral `WorkerResourceRefs` /
  `QCResourceRefs` projection plus `WorkerConfigResourceAddresses` and
  `CtyResourceAddress`, so it never imports `internal/worker/spec`. sofa fills the
  projection through `(*workerspec.Config).ResourceRefs()`.
- **FR-005**: `internal/actor/node` declares opaque `CheckpointRef{Revision,
  WorkspaceRef, BlobKeys, DomainPayload}`, `StartNodeRequest`, `NodeState`,
  `PublishPayload`, `RefRegistration`, `SourceRef`, `RefEntry`, `RefKind`, the four
  `NodeHooks` methods (`ValidateStart`, `ValidateCheckpoint`, `ValidatePublish`,
  `BuildStartDomainPayload`), the node-side error sentinels/wire codes, and the
  nil-default implementations used when no host seam is wired.
- **FR-006**: `go list -f '{{.Imports}}' ./internal/actor/node` contains no
  `internal/git`, `internal/worker/runner`, or `internal/worker/spec` entry.
- **FR-007**: `DispatchSpec.Worker` and `StartOrResumeReq.Worker` become
  `json.RawMessage` with the unchanged `json:"worker"` key; the substrate never
  interprets the plan. `internal/actor/run` keeps the typed
  `workerspec.Config` and marshals it once at dispatch (`run: encode worker config`).
- **FR-008**: The sofa domain implementation lives outside package `node`
  (`internal/actor/node/sofahooks`) and is wired at the composition roots
  (`internal/cli/server_cmd.go`, `internal/cli/worker_cmd.go`) and by
  `internal/server` for the config summary projection.
- **FR-009**: `NodeActor` state-flow behaviour is unchanged: `PENDING`,
  `QUEUED_SLOT`, `RUNNING`, `WAITING_HUMAN`, `PAUSED`, `SUCCEEDED`, `FAILED`,
  the `<5ms` intake path, decision validation and `TimelineSeq` ordering are untouched.
- **FR-010**: Persisted `NodeActor` state and every wire DTO keep their existing JSON
  field names and semantics, including `system_prompt_sensitive` and
  `prompt_sensitive`.
- **FR-011**: `go run ./cmd/nibboundary ./nib/...` and
  `go run ./scripts/check-go-quality.go` pass.

## Non-Goals

- No move of `internal/actor/node` into `nib/` (slice 188).
- No changes to `web/**`, `internal/actor/merge`, `internal/actor/gen/merge`, or the
  TLA+ contracts under `verification/tla`.
- No behavior change to Git ref naming/ownership rules, checkpoint validation, pause
  or rerun semantics.
- No cleanup of the transitional aliases (slice 191).

## Acceptance Scenarios

1. **Import boundary**: `go list -f '{{.Imports}}' ./internal/actor/node` lists neither
   `internal/git` nor `internal/worker/runner` nor `internal/worker/spec`.
2. **Nib boundary**: `go list -deps ./nib/actor/config ./nib/actor/mcpjournal` has zero
   `sofa/internal|cmd|tools` packages and `nibboundary ./nib/...` reports no warnings.
3. **Node unit suite**: the whole `NodeActor` suite (decision, pause, rerun,
   `MintScopedBlobURL`, diary interjection, cross-epoch replay, branch ledger sync,
   config/session summaries, tolerations, device passthrough) passes unchanged.
4. **Wire stability**: REST/WS/MCP/CLI tests and the run/e2e suites pass without any
   JSON key change.
5. **Quality gate**: `go run ./scripts/check-go-quality.go` reports zero failures.
