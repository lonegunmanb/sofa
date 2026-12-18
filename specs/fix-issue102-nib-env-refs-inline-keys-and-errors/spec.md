# Feature: Issue #102 — Resolve Harness Env Refs, Preserve Inline Provider Keys, and Surface Scrubbed Task Failure Errors

**Issue**: #102 (`fix(nib,runner): resolve harness env_refs, preserve inline provider keys from verified plan bundle, and surface scrubbed task failure errors`)

## Summary

Fix three production gaps in the nib/runner boundary without weakening secret
isolation:

1. Resolve authorized `harness.*.env_refs` (for example `SOFA_PROXY_URL` and
   `SOFA_NO_PROXY`) end-to-end through nib secret resolution into
   `SofaWorkerExecutor` while keeping `redact_only` strictly non-exposed.
2. Rehydrate inline `model_provider.api_key`, `bearer_token`, and sensitive
   headers in memory from the verified `.sofaplan` bundle for active providers
   without ever persisting plaintext values in `TaskSpec` or Dapr state.
3. Surface bounded, scrubbed failure diagnostics from `executor.Outcome`
   through `task.CompleteTaskReq` and `TaskActor` `TerminalReceipt` into
   `RunActor` so failed nodes report the real root cause instead of the opaque
   `"nib task failed"` fallback.

## User Stories & Acceptance Scenarios

### US-1 — Authorized harness environment references

As an operator, I declare `harness.env_refs` such as `SOFA_PROXY_URL = "SOFA_PROXY_URL"`
and `SOFA_NO_PROXY = "SOFA_NO_PROXY"` so the harness plugin receives the
configured values in the sandbox while secret values never appear in logs,
events, `TaskSpec`, or Dapr actor state.

- **SC-1.1** `model.SecretScopeHarnessEnv` is a known `SecretRef` scope and
  `secrets.ResolvedSecrets.ValuesForScope(ScopeHarnessEnv)` returns only
  entries with that scope.
- **SC-1.2** `model.SecretScopeRedactOnly` remains strictly non-exposed:
  `ValuesForScope(ScopeRedactOnly)` returns `nil`, while its values still
  scrub logs/errors/events.
- **SC-1.3** `NibTaskBridge` emits `RequiredEnvKeys` with
  `SecretScopeHarnessEnv` (not `redact_only`), and `SofaWorkerExecutor`'s
  runtime env lookup resolves them from the task `SecretAccess` when
  `LookupEnv` is nil or does not contain the key.
- **SC-1.4** Resolved harness env values are registered in the runner/task
  redactor so raw values are scrubbed from logs and failure messages.
- **SC-1.5** Cross-namespace/source isolation is preserved: `NamespacePolicy`
  rejects a source outside the owner namespace (and any `SharedSources`) for
  `harness_env` refs, and no plaintext value is serialized into `TaskSpec`.

### US-2 — Inline provider credentials from the verified plan bundle

As an operator, when a plan declares inline `model_provider.api_key` or
`bearer_token` (without `api_key_ref` / `bearer_token_ref`), the worker
rehydrates those values in memory from the verified `.sofaplan` archive so the
harness can authenticate, while `TaskSpec`/Dapr state remain free of plaintext.

- **SC-2.1** `EncodeSofaWorkerTaskPayload`/`sanitizeProviders` continues to
  strip `APIKey`, `BearerToken`, and sensitive `Headers`; `TaskSpec.Payload`
  contains zero plaintext inline credential bytes.
- **SC-2.2** After `materializeTaskBundle` verifies and extracts the
  `.sofaplan` archive into `bundleDir`, `SofaWorkerExecutor.prepareRun`
  rehydrates inline `APIKey`/`BearerToken`/sensitive `Headers` for the active
  provider addresses from the verified plan when the corresponding `*_ref` is
  unset.
- **SC-2.3** Rehydrated inline values are registered in the task redactor and
  never appear in logs, events, errors, `TaskSpec`, or Dapr state.
- **SC-2.4** Explicit `api_key_ref`/`bearer_token_ref` continue to take
  precedence; inline values are not injected when a reference is set, and no
  credential is injected for inactive providers.

### US-3 — Scrubbed task failure diagnostics end-to-end

As an operator, when a task fails, the node and run error message surfaces the
real scrubbed root cause (bounded, valid UTF-8) instead of `"nib task failed"`.

- **SC-3.1** When `w.executors.Execute(...)` returns an error (including when
  the returned outcome is already terminal `FAILED`), `nib/worker` logs the
  scrubbed message and sets `Outcome.ErrorMessage`.
- **SC-3.2** `Outcome.ErrorMessage` is bounded to at most 2048 bytes, valid
  UTF-8, and scrubbed through the task redactor so raw secrets never leak.
- **SC-3.3** `CompleteTaskReq` carries `ErrorMessage`; `TaskActor` persists it
  on `TerminalReceipt`; `GetTaskResp.Terminal` exposes it to `RunActor`.
- **SC-3.4** `RunActor.applyNibTerminalAdoptionLocked` sets
  `node.ErrorMessage` from the scrubbed receipt error message (falling back to
  `resp.Reason`, then `"nib task failed"` only when both are empty) and
  surfaces it in the run error.
- **SC-3.5** Negative/adversarial tests prove a raw secret embedded in an
  executor error is scrubbed before logging, before `CompleteTaskReq`, and in
  the final `RunActor` node/run error message.

## Functional Requirements

- **FR-1**: Add `SecretScopeHarnessEnv` to `nib/model`, `nib/worker/secrets`,
  `nib/worker/executor` constants, and task bridge ref generation.
- **FR-2**: `executorSecretLookup.runtimeLookup` resolves `harness_env` values
  from `SecretAccess` (after explicit `LookupEnv` override) and provider refs
  continue to map to the virtual LLM proxy token.
- **FR-3**: `collectSecretValues` includes `SecretScopeHarnessEnv` values so
  runner-level redaction covers them.
- **FR-4**: Rehydrate active provider inline credentials after verified bundle
  materialization; never mutate `TaskSpec` or persisted payload.
- **FR-5**: Add bounded UTF-8 scrubbed `ErrorMessage` propagation across the
  non-generated DTOs (`nib/worker/executor.Outcome`, `nib/actor/task.CompleteTaskReq`,
  `nib/actor/task.TerminalReceipt`); do not hand-edit `*_actor.gen.go`.
- **FR-6**: Preserve all existing unit/formal tests and `nib/` boundary rules.

## Non-Goals

- No changes to TLA+ protocol invariants or generated actor code.
- No plaintext credential persistence in `TaskSpec`, Dapr state, logs, events,
  checkpoints, or failure messages.
- No relaxation of `redact_only` non-exposure semantics.
