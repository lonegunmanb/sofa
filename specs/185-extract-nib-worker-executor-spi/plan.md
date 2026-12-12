# Implementation Plan — Slice 185

## Technical Context

- **Language**: Go 1.27.3, module `github.com/lonegunmanb/sofa`.
- **New package**: `nib/worker/executor` (13 source files + 6 test files).
- **Decoupled package**: `internal/worker/daemon`.
- **Adapters**: `internal/worker/runner` (`SofaNodeExecutor`, `SofaActionExecutor`,
  `SofaTrapPoller`, `SofaMergeExecutor`, `SofaSidecarOpener`).
- **Injection points**: `internal/cli/worker_cmd.go`, `internal/cli/server_cmd.go`.
- **Testing**: Tier 1 only (`go test ./... -count=1 -p 1`) + `nibboundary`.
- **Constraints**: no `nib/` → `sofa/internal|cmd|tools` imports; no `web/**`; no
  sibling-owned registry/codegen/linter paths; no behavior change; real type aliases only.

## Constitution Check

- **I. Spec-First**: `spec.md`, `plan.md`, `tasks.md` exist for this slice.
- **II. TDD**: the pre-existing daemon/runner suites are the safety net — they were the
  red signal for every boundary change and are green at the end; new `nib` unit tests
  pin the frozen value semantics.
- **III. Pure core / boundaries**: the substrate owns interfaces and DTOs only; Git,
  containers, harness plugins and HCL stay behind the SPI on the sofa side.
- **IV. Structural before behavioral**: no logic changed. The concrete bodies moved
  verbatim into sofa adapters; the only new behaviour is fail-closed nil handling
  (`daemon: action executor is not configured` / `daemon: trap poller is not
  configured`) where a previous nil was unreachable.

## Design Decisions

1. **`MergeExecutor` takes no `ExecutionEnv`** — merge execution needs only the request
   (bundle/imports dirs, Git adapter, sandbox engine, isolated lookup env), so the SPI
   stays minimal.
2. **`NodeStateStore` lives in `nib/worker/executor`, not `nib/checkpoint`** — a
   checkpoint record carries `session.DiaryInput`, and `nib/session` already imports
   `nib/checkpoint`; placing it beside the checkpoint package creates an import cycle.
3. **`ExecuteNodeRequest.Worker` is `json.RawMessage`** — `internal/worker/spec.Config`
   owns a custom `MarshalJSON`/`UnmarshalJSON`, and the daemon may not import
   `internal/worker/spec`. An opaque payload round-trips byte-for-byte, which is exactly
   the Dapr wire guarantee we need, and keeps HCL decoding on the sofa side.
4. **`MergeCandidateRequest` omits `Ledger`** — production never sets it; runner tests do,
   so the runner keeps its local `Ledger` field and the adapter leaves it nil.
5. **`ActionNodeAddress.String()` moved into nib verbatim** so `internal/action/runtime`
   can alias it without changing the rendered address.
6. **Sidecar error sentinels stay split** — the daemon keeps its own
   `worker daemon: ...` sentinels while `sidecar_manager.go` compares the nib/runner
   `worker runner: ...` sentinels through `errors.Is`, so both sides match exactly as
   before. The daemon therefore references `nibexecutor.ErrSidecar*` directly instead of
   aliasing them into the daemon namespace.
7. **A nil `SidecarOpener` is fail-closed** — `closedSidecarOpener` returns
   `SidecarErrorUnsupported` instead of silently constructing a real executor, which is
   what removed the last `internal/worker/runner` import from `sidecar_manager.go`.
8. **Adapters return unscrubbed results** — the daemon keeps every scrubbing step
   (`redactor.redactValue` + `EncodeActionWireValue` for `PollTrapResult.Output`,
   `scrubError`, `scrubMergeResult`) and the execute-action pre-validation, so the
   historical `daemon: execute_action decode config: %w` text is preserved.

## Risk & Mitigation

| Risk | Mitigation |
| --- | --- |
| Dapr wire drift | Byte-for-byte comparison of every moved DTO against the pre-slice source; JSON-shape tests in `daemon_test.go` stay green. |
| Missing scrubbing after the move | Adapters deliberately return raw results; the daemon applies `scrubError`/`redactValue`/`scrubMergeResult` exactly where it did before. |
| `nib` → `internal` leakage | `nibboundary` gate on every step plus a direct `go list` forbidden-import assertion. |
| Lost per-task blob store | `WithTaskBlobStore`/`TaskBlobStoreFromContext` moved into nib with a single shared context key; `SofaNodeExecutor` prefills `deps.BlobStore` from `env.BlobStore`. |
| Test-only behaviour change | Adapters are injected in the shared test helpers (`withDefaultExecutors`) so tests observe the same production implementations as before. |
