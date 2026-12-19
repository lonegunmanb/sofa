# Tasks — Slice 241

## Phase 1 — Specification & Design
- [x] Read Stage 14 README, design doc, and slice 241 blueprint verbatim.
- [x] Author `specs/241-python-thin-forwarder-sdk-in-nib-sdk-python/spec.md`, `plan.md` (including `## Old-Path Parity Table`), and `tasks.md`.

## Phase 2 — Package Skeleton & Proto Stubs
- [x] Create `nib/sdk/python/pyproject.toml` (PEP 517 `nib-harness-sdk`, setuptools, deps, pytest config).
- [x] Generate `harness_pb2.py` and `harness_pb2_grpc.py` into `src/nib_harness_sdk/proto/nib/harness/v2/` from `nib/proto/nib/harness/v2/harness.proto`.
- [x] Create proto package `__init__.py` files and `nib_harness_sdk/__init__.py` with public exports + proto-root bootstrap.

## Phase 3 — Manifest, Servicer, Handshake, Forwarder
- [x] Implement `manifest.py`: `BuiltinTool`, `build_capabilities` validator, `HostToolNamespace` (dual format, default `nib_host`, zero `sofa` hardcoding).
- [x] Implement `servicer.py`: `BaseHarnessServicer` with namespace normalization and safe default RPCs.
- [x] Implement `handshake.py`: `NIB_HARNESS_PLUGIN=nib-harness-v2`, protocol v2 negotiation, RSA-4096 server cert + P-521 client compat, `"plugin"`/`""` health, `GRPCController/Shutdown`, unpadded DER handshake, Unix + container `0.0.0.0:<port>` TCP, env scrub + stdout redirect.
- [x] Implement `forwarder.py`: `AsyncPipeQueue`, `AsyncTurnForwarder` (write lock, futures, `pre_flush_hook`, `flush_barrier`, automatic `FlushAck`, empty `tool_call_id` passthrough).

## Phase 4 — Tests (Red-first / Adversarial)
- [x] Write `tests/test_handshake.py`: RSA-4096 bit size, unpadded DER field, `"plugin"` health SERVING, Shutdown graceful stop, stdout noise goes to stderr, P-521 client acceptance, invalid peer rejection, negative cookie/protocol/cert/port cases, Unix temp dir cleanup, container TCP bind `0.0.0.0:<port>`.
- [x] Write `tests/test_forwarder.py`: multi-queue `FlushAck` strictly after `pre_flush_hook` frame and queue drains, empty `tool_call_id` passthrough, manifest validation positives/negatives, namespace dual-format/default/edge cases, BaseHarnessServicer normalization.
- [x] Verify no `"sofa"` string constants in `nib/sdk/python` source and no `../../` sys.path magic.

## Phase 5 — Build & Quality Gates
- [x] Run `uv run pytest` green in `nib/sdk/python`.
- [x] Build wheel via `uv build` (PEP 517 `.whl`) and verify contents/importability.
- [x] Run repo gates (`go run ./cmd/nibboundary ./nib/...`, `go run ./scripts/check-go-quality.go`) unaffected/green.

## Phase 6 — Artifacts
- [x] Write `/.sofa/artifacts/summary.md` with `## Production Wiring` and `## Rerun & Compat Tests`.

## Phase 7 — QC Round 1 Rework
- [x] QC-001: Replace `datetime.UTC` with `datetime.timezone.utc` and verify AutoMTLS startup under the advertised Python 3.10 minimum.
- [x] QC-002: Accept `supported_provider_types` in `build_capabilities` and populate the protobuf repeated field; verify serialization.
- [x] QC-003: Match non-empty `hook_call_id` replies only to their exact live hook waiter and ignore expired/unmatched IDs.
- [x] QC-004: Isolate anonymous host-tool FIFO slots from keyed requests and preserve sent anonymous slots through timeout.
- [x] QC-005: Make bounded queue puts and Flush barriers observe terminal writer failure after worker exit.
- [x] QC-006: Run async `on_start_turn` callbacks as managed background tasks so the receive loop continues dispatching replies.
- [x] QC-007: Tie proxy pumps to one connection lifetime and abort paired transports so client disconnect cancels backend gRPC RPC.
- [x] QC-008: Update `## Old-Path Parity Table` verification entries to exact delivered test names.
- [x] Re-run full Python SDK suite, wheel/import check, source-purity grep, and `nibboundary` gate; refresh summary artifact.

## Phase 8 — QC Round 2 Rework
- [x] QC-009: Exclude callback task/context from `close()` cancellation and gather, serialize/idempotently share shutdown state with overlapping external close, and drain queued frames.
- [x] QC-009: Add regression tests for callback-owned close draining a queued event, callback/external close overlap idempotency, and external close canceling a callback whose `finally` calls `close()`.
- [x] QC-010: Emit one failed `TurnResult` (`ERROR_CATEGORY_INTERNAL`) when an async `StartTurn` callback fails before a terminal result, without duplicating an already terminal turn.
- [x] QC-010: Add managed `run_turn_stream()` that reads inbound host frames and yields outgoing frames concurrently while preserving hook/tool round trips, plus live `grpc.aio` host callback-failure and hook-round-trip regression tests.
- [x] Re-run full Python SDK suite on CPython 3.10 and 3.13, isolated wheel/import check, source-purity scan, and `nibboundary` gate; refresh summary artifact.

## Phase 9 — QC Round 3 Rework
- [x] QC-010/QC-011: Mark host input closed on inbound EOF, fail pending host round trips with `host turn stream ended`, reject late hook/host-tool operations after EOF, and keep `run_turn_stream()` draining active/late callback events and terminal `TurnResult` instead of returning OK/EOF early.
- [x] Add red-first live `grpc.aio` half-close regressions: delayed callback emits event plus successful `TurnResult`, pending host hook fails promptly, and late host round trip after EOF fails closed.
- [x] Verify the half-close test fails before the fix (`frames == 0`) and passes after; confirm existing QC-010 callback failure live tests remain green.
- [x] Run full Python SDK suite on CPython 3.10 and 3.13 (49 passed each), isolated wheel/import check, source-purity scan, and `nibboundary` gate; refresh summary artifact.
