# Implementation Plan: Slice 208

## Constitution Check

- **Spec-first**: `spec.md`, `plan.md`, and `tasks.md` are authored before
  production code.
- **Strict TDD**: failing resolver/redactor, model validation, worker, and
  server tests are written before implementation.
- **Pure `nib` boundary**: `nib/worker/secrets` imports only stdlib,
  `nib/model`, and `nib/redact`; no `sofa/internal`, HCL/`cty`, or Git imports.
- **No test backdoors**: resolution is injected through the production
  `SecretResolver` interface and backed by `os.LookupEnv` by default.
- **Quality gates**: every production function stays within `funlen <= 80` and
  `gocognit <= 30`; no complexity `//nolint` abuse.
- **Single-slice isolation**: no changes under `nib/actor/registry/**`,
  `nib/sched/**`, `nib/daprhost/**`, or `nib/artifact/**`.

## Architecture

1. **Model contract (`nib/model/task.go`)**
   - Export the closed scope constants (`llm_proxy`, `git_cred_helper`,
     `redact_only`).
   - Add `SecretRef.UnmarshalJSON` with `DisallowUnknownFields` so any inline
     plaintext field (`value`, `plaintext`, `secret`, `token`, ...) is rejected
     at every JSON entry point (REST, Dapr actor, worker).
   - Strengthen `SecretRef.Validate` to require logical-name syntax, an
     uppercase host-key `Source`, a supported `Scope`, and no known inline
     plaintext patterns. Validation errors never echo rejected values.

2. **Secret resolver (`nib/worker/secrets/resolver.go`)**
   - Define `SecretResolver` (`Resolve(ctx, owner, refs) (*ResolvedSecrets, error)`).
   - Define `Authorizer` and `NamespacePolicy`: validates `OwnerRef`, restricts
     `AllowedNamespaces`, enforces the closed scope set, and binds `Source` to
     the normalized owner namespace prefix (`SOFA_`, `R42_`, `EXT_`, ...),
     with optional explicit `SharedSources`.
   - Define `HostResolver` backed by `LookupEnv` (default `os.LookupEnv`) and a
     `NamespacePolicy`. Missing/empty sources, duplicate names, invalid refs,
     and unauthorized owners/scopes return structured `*ResolveError` values
     with sentinel wrapping and secret-free messages.
   - Define `ResolvedSecrets`: immutable task-scoped entries, `ValuesForScope`
     (never exposing `redact_only`), `Scrub`, `ScrubStreamChunk` using the
     8 KiB window, `ScrubJSON` for recursive JSON-string scrubbing, `Stream()`
     returning a stateful `StreamScrubber`, and `Clear()` zeroing entries and
     dropping the redactor reference.
   - Keep `StreamScrubber.Write` using a prefix-aware stream cut so partial
     pattern prefixes are retained across writes while non-secret text is
     emitted immediately; `StreamScrubber.Flush` scrubs and releases the tail.

3. **Prefix-aware stream redaction (`nib/redact/redactor.go`)**
   - Preserve `ScrubStreamChunk` and its fixed 8 KiB holdback contract.
   - Add `ScrubStreamPrefix(raw, maxHoldback)` that scans registered patterns
     greedily from left to right, emits the largest provably safe scrubbed
     prefix, and holds back only trailing bytes that could still form a
     registered pattern (including shorter patterns that are prefixes of
     longer ones). The held tail stays bounded by
     `min(MaxPatternLen()-1, maxHoldback)`; inputs whose patterns exceed the
     cap delegate to `ScrubStreamChunk`.

4. **Worker integration (`nib/worker/*.go`, `nib/worker/executor/*.go`)**
   - Add optional `executor.SecretAccess` / `executor.SecretRuntime` SPI types
     so trusted in-process host components can consume task-scoped secrets by
     scope without adding a raw-secret method to the plugin-facing `Runtime`
     interface.
   - Extend `worker.Options` with `SecretResolver` (defaults to `HostResolver`)
     and optional `EventSink`.
   - On `start_task`, perform cheap admission checks, resolve `SecretRefs` in
     memory outside the worker mutex, re-check admission, and reject failures
     with structured HTTP status/codes (`403` unauthorized, `422` invalid or
     unavailable) while clearing any resolved memory.
   - Store `*ResolvedSecrets` only on the in-memory `activeTask`; `runTask`
     installs it in the task runtime and `defer`s `clearSecrets()`.
   - Wrap `EventSink` with a task-scoped scrubbing sink (`nib/worker/events.go`)
     that lives on `taskRuntime`, so `Runtime.Events()` returns the same
     stateful sink across calls. Each stream key (event type + payload path)
     owns a persistent `StreamScrubber`; JSON string fields are decoded,
     stream-scrubbed, and re-encoded to keep payloads valid JSON, while raw
     non-JSON payload fragments share a raw text stream. Event types and JSON
     keys are scrubbed statelessly; all string values use the task stream
     scrubbers. Task exit clears all stream state before clearing secrets.
   - Scrub outcome artifact refs/digest and error-digest input, and scrub
     checkpoint data/metadata before blob persistence and TaskActor calls.
   - Keep `AssignedTask` and `TaskSpec` unchanged (logical refs only) and never
     mutate environment variables or expose secrets through `Sandboxes()`.

5. **Server validation (`nib/server/*.go`)**
   - Validate `TaskSpec.SecretRefs` on `POST /api/v1/tasks`, returning `422
     INVALID_SECRET_REF` (or `400 INVALID_INPUT` for unknown inline fields
     rejected by JSON decoding) before calling the TaskActor.
   - Validate `GetTaskResp.Spec.SecretRefs` before writing a task response; if
     state contains a plaintext-looking reference, fail with a structured
     `502 TASK_STATE_INVALID` instead of echoing it.
   - Keep REST/WS task payloads limited to IDs/generation/status; add tests
     proving no raw secret appears in REST or WS frames.

6. **Tests**
   - `nib/worker/secrets/resolver_test.go`: authorization matrix, structured
     errors, scope exposure, `redact_only`, cross-8 KiB boundary streaming,
     JSON scrubbing, and `Clear` behavior.
   - `nib/worker/secrets_integration_test.go`: worker admission rejection, event
     sink scrubbing (including a regression where one secret crosses the
     payload boundary of two consecutive `Emit` calls and neither emitted
     payload can reconstruct it), outcome/checkpoint scrubbing, `AssignedTask`
     zero-leak, process/container env zero-injection, and post-task clearing.
   - `nib/redact/redactor_test.go`: prefix-aware stream scrubbing emits
     unrelated text immediately, holds partial/short-prefix patterns across
     chunks, handles the 8 KiB boundary, and matches `Scrub` across arbitrary
     chunkings.
   - `nib/model/task_test.go`: strict JSON field rejection and inline plaintext
     value rejection.
   - `nib/server/tasks_test.go`: submit validation, invalid state response
     protection, and REST/WS zero-leak assertions.

## Complexity Tracking

No intentional exceptions to `funlen <= 80`, `gocognit <= 30`, or linter
gates. Resolver, policy, streaming, worker admission, and server validation
logic are split into small single-purpose helpers.
