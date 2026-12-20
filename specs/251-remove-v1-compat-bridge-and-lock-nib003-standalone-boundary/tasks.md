# Tasks: Slice 251

1. [x] Extend `nibboundary` with `[NIB003]` + red-first analyzer tests.
2. [x] Move `pkg/grpcutf8` -> `nib/grpcutf8` with outer aliases; update nib callers + `cmd/sofa-executor`.
3. [x] Move executor proto + generated stubs -> `nib/proto/nib/executor/v1` + `nib/pkg/nibexecutor/v1`; outer aliases; update nib callers.
4. [x] Make `nib/harness/runtime` v2-only (remove v1 bridge, v1 fields/negotiation/RPC/converters); convert utf8 helper.
5. [x] Remove v1 empty-tool-table / legacy manifest + anonymous hook fallback in `nib/session`.
6. [x] Upgrade test plugins (loopback, capprobe x2, scripted) and mock openers/capabilities to v2 + BuiltinTools.
7. [x] Migrate codex plugin to standalone nib/sdk/go v2 (zero sofa go.mod).
8. [x] Delete `pkg/harnessplugin`, `proto/sofa/harness/v1`, stale v1 imports/tests.
9. [x] Run all verification gates and write `/.sofa/artifacts/summary.md` with Production Wiring + Rerun & Compat Tests.

## Expanded Scope: Codex Stateless v2 Native-ID/Source Forwarding

- [x] Forward Codex native `tool_call_id` and observation source/channel (`HOOK`/`STREAM`, `subagent_id`) faithfully on v2 PreToolUse/PostToolUse observations (empty ID when absent, never forged).
- [x] Ensure Codex plugin forwards ordered turn observations/pipes through `nib/sdk/go` `TurnForwarder`/`PipeChannel`/pre-flush fence (Flush runs app-server stdout fence before draining events) with no local in-flight tool ledgers or dual-observer caches.
- [x] Add adversarial tests covering native-ID passthrough, cross-channel correlation, missing-ID behavior, and flush ordering; run plugin + nib/session suites.

## QC Rework Round 1

- [x] QC-001: reject invalid v2 capabilities in runtime `Open` (including post-replacement) and `bindOpenedSessionGates` without transport-only fallback; add runtime/runner rejection tests.
- [x] QC-002: keep baseline-compatible logical descriptor path `nib/executor/v1/executor.proto` for both services, re-export `File_nib_executor_v1_executor_proto` from `pkg/nibexecutor/v1`, add descriptor compatibility test.
- [x] QC-003: forward original host-tool request args unchanged in Codex `callHostTool`; redact only logging/observability/model-facing copies; add token-shaped filename regression test.
- [x] QC-004: canonicalize Codex `apply_patch` move source+destination subjects across hook patch text and app-server fileChange item shapes; add distinct-ID release and concurrent ambiguity tests.
- [x] QC-005: point root `buf.yaml` module path at `nib/proto`.
