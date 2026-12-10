# Feature Specification: Harness Proto & Runtime Native Session Fork Contract (`168-harness-proto-and-runtime-session-fork`)

**Feature Branch**: `168-harness-proto-and-runtime-session-fork`

**Created**: 2026-12-10

**Status**: Approved

**Input**: `docs/stage11/README.md`, `docs/stage11/sidecar-ask-native-fork-design.md` (D1), `docs/stage11/168-harness-proto-and-runtime-session-fork.md`, `proto/sofa/harness/v1/harness.proto`, `internal/harness/runtime/{types,client}.go`, `plugins/sofa-harness-copilot/internal/server/server.go`, `plugins/sofa-harness-agy/src/sofa_harness_agy/servicer.py`.

## Scope

Slice 168 is the protocol foundation for Stage 11 Sidecar Ask. It only adds the native session-fork contract and honest capability reporting. It does **not** implement real fork behavior for `claude` / `codex` (slice 169), and it must not touch `internal/worker/**`, `internal/actor/**`, `internal/server/**`, or `web/**`.

### User Story 1 - Protocol Fields and Regenerated Bindings (Priority: P1)

`proto/sofa/harness/v1/harness.proto` declares:

- `GetCapabilitiesResponse.supports_session_fork = 9` (`bool`)
- `OpenSessionRequest.fork_from_session_id = 20` (`string`)

Go bindings (`pkg/harnessplugin/v1/harness.pb.go`) and the bundled Python bindings of `plugins/sofa-harness-agy` and `plugins/sofa-harness-claude` are regenerated so both languages can read/write the new fields.

**Independent Test**: `go build ./pkg/harnessplugin/...` exposes `GetSupportsSessionFork()` and `GetForkFromSessionId()`; Python import of `harness_pb2` accepts `fork_from_session_id` and exposes `supports_session_fork`.

---

### User Story 2 - Runtime Capability Passthrough and Mutual Exclusion (Priority: P1)

`internal/harness/runtime`:

- `Capabilities.SupportsSessionFork` reports the plugin capability bit.
- `SessionConfig.ForkFromSessionID` carries the source session ID.
- `GRPCClientOpener.Open` rejects a config whose `ResumeSessionID` **and** `ForkFromSessionID` are both non-empty (after `TrimSpace`) with a clear error **before** sending any RPC.
- `Open` forwards `ForkFromSessionID` into `OpenSessionRequest.fork_from_session_id`.
- Structured errors preserve `Category` and `HTTPStatusCode`, and the package exports `IsUnsupportedCapability(err error) bool` and `IsSessionNotFound(err error) bool` so later slices can map to HTTP `422` / `404` without string matching.

**Independent Test**: Unit tests call `Open` with both fields set and assert no RPC was observed; a fake `AgentHarnessClient` asserts the fork field is transmitted; error helpers match wrapped errors.

---

### User Story 3 - Honest Non-Fork Harnesses (`copilot` and `agy`) (Priority: P1)

- `sofa-harness-copilot` `GetCapabilities` returns `SupportsSessionFork: false`.
- `sofa-harness-copilot` `OpenSession` with a non-empty `ForkFromSessionId` returns `ErrorDetail{Category: ERROR_CATEGORY_UNSUPPORTED_CAPABILITY, HttpStatusCode: 422, Message: "copilot harness does not support native session fork"}` and creates no new session.
- `sofa-harness-agy` `GetCapabilities` returns `supports_session_fork=False`.
- `sofa-harness-agy` `OpenSession` with a non-empty `fork_from_session_id` returns the equivalent `ERROR_CATEGORY_UNSUPPORTED_CAPABILITY` / HTTP 422 error and creates no new session.

No transcript-replay fallback is allowed.

**Independent Test**: Go and Python unit tests assert capability false and the structured 422 error for non-empty fork IDs, and assert no session was opened.

---

### User Story 4 - Contract Documentation (Priority: P2)

`docs/harness-plugin-contract.md` documents the two new fields, mutual exclusion, supported-harness matrix, and the 422 unsupported-capability error.

**Independent Test**: Documentation diff contains the field numbers and semantics.

## Requirements

- **FR-001**: `supports_session_fork` MUST be field number `9` on `GetCapabilitiesResponse`.
- **FR-002**: `fork_from_session_id` MUST be field number `20` on `OpenSessionRequest`.
- **FR-003**: Runtime MUST reject `resume_session_id` + `fork_from_session_id` before any RPC.
- **FR-004**: Runtime MUST forward `ForkFromSessionID` verbatim.
- **FR-005**: Runtime structured errors MUST preserve category and HTTP status; helpers MUST use `errors.As` so wrapped errors resolve.
- **FR-006**: `copilot` and `agy` MUST report `false` and reject non-empty fork IDs with 422 `ERROR_CATEGORY_UNSUPPORTED_CAPABILITY`, without constructing a session.
- **FR-007**: Regenerated Go and Python bindings MUST reflect the new fields.
- **FR-008**: Protocol documentation MUST be updated.

## Forbidden Areas

`internal/worker/**`, `internal/actor/**`, `internal/server/**`, `web/**`, real `claude`/`codex` fork logic, and any Stage 7 Track A IM types.
