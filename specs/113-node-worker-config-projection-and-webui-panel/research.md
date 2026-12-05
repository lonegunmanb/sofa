# Research: Slice 113

## R1 — Where does the authoritative config live?

`NodeActor` persists `DispatchSpec` in its state (`internal/actor/node/types.go`). It already
derives `SessionConfigSummary` from `dispatch.Worker` in `sessionSummariesFromDispatch`. The
projection is therefore a pure function of an already-persisted value, not a new data source.

**Decision**: add `WorkerConfig *WorkerConfigSummary` to `GetNodeStateResp` and populate it in
`GetState` from `state.Dispatch`. No new persistence, no new RPC.

## R2 — How can a `PENDING` node be described?

The compiled `.sofaplan` is stored per Run and already loadable through
`Server.loadPlanArchive` (used by diverge/HCL export). `locatePlanNode` resolves a canonical
address, including expanded dynamic instance addresses, and returns the declaring block plus its
scope and ancestors. `dynamicWorkerItem` and `applyeval.EvalSerializedWorkerSlice` already
materialize the two fragment kinds.

**Decision**: reuse all four helpers. Decode plain workers through the newly exported
`applyeval.DecodeWorkerConfigFromPlanVal` (thin wrapper over the existing unexported decoder) so
there is no second decoder.

## R3 — How are sandbox/harness/provider details resolved in the static path?

The plan node only carries an `address` reference. Full config lives in sibling resource nodes of
the same module scope (and its ancestors). The run actor's `decodeSandboxFromPlanConfig` /
`decodeHarnessFromPlanConfig` / `decodeProviderFromPlanConfig` are unexported and actor-internal.

**Decision**: implement equivalent read-only decoders in `internal/server/node_config.go`, keyed
by both canonical and block address, scanning only `sandbox`, `harness` and `model_provider`
nodes. Lookup misses keep the `Address` only, matching the dispatch path.

## R4 — Which sensitivity marker is authoritative?

The repository marks sensitive cty values with `golden.SensitiveMark` (`"sensitive"`), while the
blueprint names `cty/marks.Sensitive`. Both are the same string at runtime but different Go keys.

**Decision**: `hasSensitiveMark` checks both keys, and `sanitizeCtyToAny` does the same. Existing
`internal/actor/run/sensitive_vars.go` behaviour (inherit marks, unmark level-by-level) is copied
for the server-side secret collector.

## R5 — Who redacts sensitive input variables?

`plan.Plan` exposes `Context() map[string]cty.Value`, not `Variables()`. The run package's
`collectSensitiveVarValues` walks `Context()["var"]` for string leaves under a sensitive mark.

**Decision**: reimplement the same walk in `internal/server/node_config.go` (the run package is
out of scope) and pass the values to `redact.New(...)`. `redactWorkerConfigSummary` then scrubs
prompt, system prompt, criteria values, harness option strings and provider endpoint/refs.

## R6 — What exactly is secret in a provider config?

`provider.Config` keeps inline `APIKey`/`BearerToken` pointers and a `Headers cty.Value`.
The UI only needs to know *whether* an inline credential is configured and which header names
exist.

**Decision**: expose `has_inline_api_key`, `has_inline_bearer_token`, `api_key_ref`,
`bearer_token_ref`, and `header_keys` (sorted keys after `UnmarkDeep`, values never read).

## R7 — How are unknown values represented?

A `PENDING` plan may still contain unknown expressions that depend on upstream outputs.

**Decision**: `sanitizeCtyToAny` returns `"(known after apply)"` for unknown scalars/collections;
prompts and criteria get `*_deferred = true` with empty text rather than a fabricated value.

## R8 — Frontend lazy HCL race safety

Switching nodes while a `getNodeHCL` request is in flight can render the wrong source.

**Decision**: a monotonically increasing `hclGen` is captured before the request and compared
after it resolves; `(runId, nodeAddr)` changes bump the generation, clear the cached text/error,
mark the document unloaded and close the disclosure.

## R9 — Why not reuse `NodeInspectorDrawer` session markup?

`NodeInspectorDrawer.vue` is a modal-scale view with its own scroll ownership. The inline card is
`456 × 336 px` and must not add a second scroll container.

**Decision**: `NodeConfigTab` renders a compact `meta-grid`, reusing only the token-formatting
concept (`input · output · reasoning · cache read` with thousands separators), not the drawer
component.

## R10 — Why `v-show` for all four panels?

`NodeInlinePanel` owns the single scroll chain (`flex: 1; min-height: 0; overflow-y: auto`).
Switching to `v-if` would remount the log stream, lose scroll position and re-trigger tail loads.

**Decision**: keep `v-show` on all four sections and keep `activeTab = ref('logs')`.
