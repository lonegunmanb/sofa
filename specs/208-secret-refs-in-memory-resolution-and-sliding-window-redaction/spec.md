# Feature Specification: Slice 208 — `SecretRefs` In-Memory Resolution and 8 KiB Sliding-Window Redaction

## Summary

Implement the six `SecretRefs` security principles from the Stage 13 design
section 3.1 inside the standalone `nib` worker and server. `TaskSpec` continues
to carry only logical `SecretRef{Name, Source, Scope}` references; the trusted
`nib/worker` resolves the referenced host values in memory on task admission,
enforces `OwnerRef` and `Scope` authorization, installs a task-level
`nib/redact` redactor backed by the 8 KiB cross-chunk sliding window, and clears
all resolved references when the task ends. No plaintext secret may reach
Actor State, events, checkpoints, logs, generic REST/WS responses, or sandbox
environment variables.

## User Stories

### US1 — In-memory `SecretRef` resolution with least-privilege authorization

As a `nib` operator, I can attach logical `SecretRef`s to a `TaskSpec` and have
the trusted worker resolve them from existing host secret facilities (OS
environment by default) into task-scoped memory while rejecting unauthorized
owners, scopes, and suspicious inline plaintext values with structured errors.

**Acceptance criteria**:
- `nib/worker/secrets` defines the `SecretResolver` interface, an
  `OwnerRef` + `Scope` authorization policy, and a host-backed in-memory
  implementation that reuses `os.LookupEnv` (or an injected `LookupEnv`) with
  no external KMS dependency.
- Allowed scopes are `"llm_proxy"`, `"git_cred_helper"`, and `"redact_only"`.
- A resolved `SecretRef` is returned to trusted host code only for its declared
  consumer scope; `"redact_only"` values are never returned by any value
  accessor and are used only for redaction.
- Invalid `OwnerRef` (`Namespace`/`Kind`/`ID`), cross-namespace sources,
  disallowed namespaces, unknown scopes, duplicate reference names, missing or
  empty host sources, and invalid/plaintext-looking references are rejected
  with a structured `*ResolveError` that never includes the secret value.
- Worker task admission rejects resolution failures without invoking the
  executor and returns structured HTTP error codes.

### US2 — 8 KiB sliding-window redaction for task output streams

As a `nib` operator, I can stream logs or tool output that contains a resolved
secret split across an 8 KiB chunk boundary and have every occurrence replaced
with `[redacted]` with zero plaintext residue.

**Acceptance criteria**:
- The worker automatically registers every value resolved for a task with a
  task-level `nib/redact.Redactor` using the 8 KiB holdback window
  (`redact.Redactor.ScrubStreamChunk(..., 8192)`).
- A stateful task stream scrubber carries the raw holdback tail across writes,
  emitting only scrubbed prefixes and never flushing a partial secret.
- The event sink keeps task-scoped stream scrubber state across consecutive
  `Emit` calls (including calls that re-request `Runtime.Events()`), applies
  it to streaming/log string fields and raw payload fragments, and holds back
  only trailing bytes that could still complete a registered secret pattern,
  so unrelated payload text is forwarded immediately and JSON payloads remain
  valid JSON.
- A secret positioned exactly across the 8 KiB buffer boundary is completely
  replaced by `[redacted]` after the stream is flushed.
- Resolved references and the task-level redactor are cleared when the task
  finishes, when the worker fences the task, or when admission is rejected
  after resolution.

### US3 — Zero plaintext persistence, event leakage, response leakage, and container-env injection

As a `nib` security reviewer, I can verify that raw secret values never appear
in persisted task state, emitted events, checkpoint metadata/data, generic
REST/WS responses, or sandbox environment variables.

**Acceptance criteria**:
- `SecretRef` JSON decoding rejects unknown inline plaintext fields (for
  example `value`, `plaintext`, `secret`, or `token`) and `SecretRef.Validate`
  rejects non-logical names/sources and unsupported scopes without echoing the
  rejected value.
- The server validates `TaskSpec.SecretRefs` on submission and refuses to echo
  invalid or plaintext-looking references from task responses.
- The worker wraps its `EventSink` so event types and JSON payloads are
  scrubbed before forwarding; the worker never forwards raw values to the
  underlying sink, and a secret split across consecutive event payloads cannot
  be reconstructed from any emitted event payloads.
- `nib/redact` retains the existing `ScrubStreamChunk` 8 KiB contract and adds
  a prefix-aware streaming helper used by the event scrubber so only partial
  pattern tails are held back across payload boundaries.
- Worker outcomes (artifact refs/digest) and checkpoint data/metadata are
  scrubbed before settlement and before blob persistence.
- The executor receives the original `AssignedTask` with logical `SecretRef`s
  only; the worker never writes resolved values into process/container
  environment variables, and the sandbox capability remains nil/free of
  secrets.
- The server's WS task lifecycle payloads and REST task responses contain no
  resolved secret value.

### US4 — Quality gate and boundary compliance

As a Stage 13 gatekeeper, I can verify the slice passes all repository gates
without touching parallel sibling areas.

**Acceptance criteria**:
- `go test ./nib/worker/... ./nib/redact/...` passes.
- `go run ./cmd/nibboundary ./nib/...` passes.
- `go run ./scripts/check-go-quality.go` passes, including `gofmt`, `go vet`,
  `golangci-lint` with `funlen <= 80`, `gocognit <= 30`, `errorlint`, `nilerr`,
  `noctx`, `bodyclose`, `durationcheck`, and `nolintlint`.
- No files under `nib/actor/registry/**`, `nib/sched/**`, `nib/daprhost/**`,
  or `nib/artifact/**` are modified.

## Non-Goals

- No new external KMS service or keyring integration.
- No `ProcessExecutor` UDS/gRPC SPI or `sofa-executor` implementation (Slice 209).
- No host LLM proxy gateway implementation (Slice 211).
- No container sandbox launcher implementation; this slice guarantees no
  secret injection into environment maps and keeps the sandbox capability
  opaque and secret-free.
- No changes to `nib/actor/registry`, `nib/sched`, `nib/daprhost`, or
  `nib/artifact`.
