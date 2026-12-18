# Implementation Plan: Issue #102

## Constitution Check

- **Spec-First Delivery**: This `spec.md`/`plan.md`/`tasks.md` bundle precedes
  all production edits.
- **Strict TDD**: Failing regression tests are written before production code in
  `tasks.md`.
- **Pure Core & Real-Dependency Boundaries**: Secret scope policy, payload
  sanitization, error bounding/scrubbing, and DTO flow remain deterministic
  pure-Go tests; archive verification and producer wiring are tested through
  the existing verified `.sofaplan` archive helpers.
- **Runtime Enforcement**: Authorization stays in `NamespacePolicy`; redaction
  stays in `secrets.ResolvedSecrets` and the runner redactor; no prompt-trust
  shortcuts.
- **Single-Node & Distributed Parity**: The same nib task DTOs and secret
  scopes serve embedded and distributed modes.
- **Research-First & Surgical Sizing**: Three tightly scoped fixes on the same
  task dispatch/result path, each independently testable.

## Design Decisions

### 1. Dedicated `harness_env` secret scope

- Add `SecretScopeHarnessEnv = "harness_env"` to `nib/model/task.go`.
- Map `RequiredEnvKeys` to `model.SecretScopeHarnessEnv` in
  `internal/actor/run/nib_task_bridge.go` (`nibSecretRefs`). Preserve the
  existing scope-merging hierarchy so a stronger credential scope
  (`llm_proxy`/`git_cred_helper`) can replace `redact_only` or `harness_env`,
  while any attempt to add `harness_env` over an existing credential scope is
  accepted as a weaker duplicate (not a conflict).
- Add `ScopeHarnessEnv` to `nib/worker/secrets` (`IsKnownScope` and
  `ValuesForScope`). `ScopeRedactOnly` remains explicitly excluded from
  `ValuesForScope`.
- Add `SecretScopeHarnessEnv` to `nib/worker/executor/spi.go`.
- In `executorSecretLookup.runtimeLookup`: keep provider-ref virtual token
  precedence, then explicit `override` (`e.LookupEnv`), then
  `secrets.ValuesForScope(nibworker.SecretScopeHarnessEnv)[name]`.
- Include `SecretScopeHarnessEnv` in `collectSecretValues` so runner logs and
  events scrub these values too. `ResolvedSecrets` already registers all
  resolved values (including harness env and `redact_only`) in its redactor.

### 2. Verified-plan inline provider credential rehydration

- Keep `sanitizeProviders` stripping `APIKey`, `BearerToken`, and sensitive
  `Headers` from `TaskSpec` payloads.
- `materializeTaskBundle` returns the verified `*plan.LoadedArchive` (or
  extracted plan) alongside `ExtractDir`; when no plan artifact exists, the
  existing `payload.BundleDir` behavior is preserved.
- In `prepareRun`, after materialization and before building
  `NodeExecutionRequest`, rehydrate inline `APIKey`, `BearerToken`, and
  sensitive `Headers` only for the effective active providers
  (`collectNibProviderRefs` equivalent active addresses) from the verified
  `LoadedArchive.Plan` nodes when `APIKeyRef`/`BearerTokenRef` are unset.
- Merge rehydrated values into the task redactor: `ResolvedSecrets` has no
  public merge method yet; add an in-memory `WithExtraValues`/`MergeValues`
  helper (scoped to the task, cleared on `Clear`) or extend the executor's
  redactor values so logs/errors/events scrub inline secrets. Prefer an
  append-only `ResolvedSecrets.AddRedactionValues(values []string)` that keeps
  `redact_only` non-exposed while registering patterns in the redactor.

### 3. Scrubbed failure diagnostics end-to-end

- Add `ErrorMessage string` (`json:"error_message,omitempty"`) to:
  - `nib/worker/executor.Outcome`
  - `nib/actor/task.CompleteTaskReq`
  - `nib/actor/task.TerminalReceipt`
- In `nib/worker/execute.go`:
  - Add `sanitizeOutcomeError(message string, sec *secrets.ResolvedSecrets) string`
    that scrubs, normalizes to valid UTF-8, trims, and bounds to <=2048 bytes
    without splitting a UTF-8 rune.
  - In `normalizeOutcome`, when `execErr != nil`, always set
    `outcome.ErrorMessage = sanitizeOutcomeError(execErr.Error(), sec)` (even
    when the status is already terminal `FAILED`), and log it through the
    worker's logger (scrubbed).
  - In `scrubOutcome`, scrub `ErrorMessage` too.
  - In `settleTask`, pass `ErrorMessage` to `CompleteTaskReq`.
- In `nib/actor/task/domain/terminal.go`, persist `req.ErrorMessage` on
  `TerminalReceipt` (validated/bounded defensively at domain boundary without
  altering the state machine). Keep `Complete` duplicate detection on status +
  digest so idempotent retries remain stable.
- In `internal/actor/run/nib_terminal_ack.go`, map
  `receipt.ErrorMessage` into `nibTerminalAdoption.FailureReport` (fallback to
  `resp.Reason`), and `applyNibTerminalAdoptionLocked` surfaces it to node/run
  errors (fallback `"nib task failed"` only when empty).
- Do not hand-edit `nib/actor/gen/task/task_actor.gen.go`; DTOs live in
  non-generated `nib/actor/task/types.go`. Verify formal/unit tests remain
  green.

## Old-Path Parity Table

| # | Touched seam | Old path / behavior | New path / behavior | Compatibility & invariants | Blast radius / callers |
|---|---|---|---|---|---|
| 1 | `nib/model/task.go` — `SecretScope*`, `validateSecretRefScope` | Scopes: `llm_proxy`, `git_cred_helper`, `redact_only`. | Add `SecretScopeHarnessEnv = "harness_env"` accepted by `Validate`. | All existing scopes unchanged; `redact_only` semantics unchanged; unknown scopes still rejected. | `nib/worker/secrets`, `nib/worker/executor`, `internal/actor/run/nib_task_bridge.go`, tests. |
| 2 | `nib/worker/secrets/resolver.go` — `Scope*`, `IsKnownScope`, `ValuesForScope` | `ValuesForScope` exposes only `llm_proxy` and `git_cred_helper`; `redact_only` never exposed. | Add `ScopeHarnessEnv` to known scopes and `ValuesForScope` allowlist; `redact_only` still returns `nil`. | `ResolvedSecrets` registers every resolved value in redactor; `Clear` wipes entries/redactor; no new serialization. | `TaskWorker.resolveSecrets`, `executorSecretLookup`, `llm_proxy`, `host_helper`, tests. |
| 3 | `nib/worker/executor/spi.go` — scope constants, `Outcome` | `Outcome` has `Status`, `OutcomeDigest`, `ArtifactRefs`, `FinishedAt`. | Add `SecretScopeHarnessEnv`; add `ErrorMessage` JSON field to `Outcome`. | Additive JSON omitempty field; existing executor plugins ignore/omit it. | `nib/worker/execute.go`, `SofaWorkerExecutor.settleRun`, builtin executors, process executor. |
| 4 | `internal/actor/run/nib_task_bridge.go` — `nibSecretRefs`, `appendNibSecretRef` | `RequiredEnvKeys` mapped to `redact_only`. | Map `RequiredEnvKeys` to `harness_env`; strengthen scope merge so `harness_env`/`redact_only` can be upgraded by credential scopes and weaker duplicates accepted. | `ProviderRefs` remain `llm_proxy`, git refs remain `git_cred_helper`; conflicting sources still rejected; no plaintext in `TaskSpec`. | `BuildWorkerTaskSpec`, `DispatchWorker`, Diverge dispatch, bridge tests. |
| 5 | `internal/worker/runner/sofa_worker_executor.go` — `executorSecretLookup.runtimeLookup`, `collectSecretValues` | `runtimeLookup`: provider refs -> virtual token, else `e.LookupEnv` override, else `false`. `collectSecretValues` scrubs only `llm_proxy` + `git_cred_helper` + proxy token. | `runtimeLookup` falls back to `SecretAccess.ValuesForScope(harness_env)[name]`; `collectSecretValues` includes `harness_env`. | Provider refs still never expose raw provider keys; `LookupEnv` override still works (`SOFA_PLUGIN_DIR`); nil `LookupEnv` now resolves harness env refs. | `prepareRun` -> `buildNodeExecutionRequest` -> `MaterializeHarnessEnv`, MCP/tool/provider materializers, runner redactor. |
| 6 | `internal/worker/runner/sofa_worker_executor.go` — `materializeTaskBundle`, `prepareRun`, `sanitizeProviders` | `sanitizeProviders` strips inline credentials before `TaskSpec`; `materializeTaskBundle` verifies/extracts archive but discards `LoadedArchive` except `ExtractDir`. | Keep stripping on encode; return verified `LoadedArchive` (or plan) from `materializeTaskBundle`; rehydrate inline `APIKey`/`BearerToken`/sensitive `Headers` for active providers in-memory after verification; register values in redactor. | `TaskSpec`/Dapr state contain zero plaintext; explicit `*_ref` takes precedence; inactive providers/unknown addresses do not receive credentials; `bundleDir` fallback without plan artifact unchanged. | `SofaWorkerExecutor.Execute`, `prepareRun`, `buildNodeExecutionRequest`, `workerOutcomeDigest`, bundle tests. |
| 7 | `internal/worker/runner/sofa_worker_executor.go` — `settleRun`, `failedExecutorOutcome` | Failed execution returns `Outcome{Status: Failed}` plus error; outcome has no message field. | Populate `Outcome.ErrorMessage` from scrubbed `runErr` (and scrubbed `failedExecutorOutcome` error) in addition to returning the error. | Existing status/digest/artifacts semantics preserved; caller `nib/worker` still gets error for logging. | `nib/worker/execute.go` `normalizeOutcome`, `settleTask`. |
| 8 | `nib/worker/execute.go` — `runTask`, `normalizeOutcome`, `settleTask`, `scrubOutcome` | Terminal outcome short-circuits before recording `execErr`; error only hashed; `CompleteTaskReq` has no error message. | Scrub + bound <=2048 UTF-8 bytes, log scrubbed error, set `Outcome.ErrorMessage` even for terminal outcomes, scrub in `scrubOutcome`, pass to `CompleteTaskReq.ErrorMessage`. | `redact_only` + all scopes scrub before log/wire; existing digest behavior preserved (digest computed when err and missing); no raw secrets in logs/state. | `TaskWorker.runTask`, `settleTask`, `TaskActor` client. |
| 9 | `nib/actor/task/types.go`, `nib/actor/task/domain/terminal.go` | `CompleteTaskReq` has digest/artifacts/finished; `TerminalReceipt` has task/generation/status/digest/artifacts/finished/acked. | Add `ErrorMessage` to both; `finalizeTerminal` copies bounded req error into receipt. | Generated `task_actor.gen.go` uses non-generated DTOs; no hand edits. `completeDuplicate` remains status+digest idempotent; TLA+ protocol state unchanged. | `nib/actor/gen/task`, `nib/server` Dapr client, `nib/client`, `RunActor` terminal adoption, domain/generated tests. |
| 10 | `internal/actor/run/nib_terminal_ack.go` — `adoptNibTerminalReceipt`, `nibTerminalAdoption`, `applyNibTerminalAdoptionLocked` | `FailureReport` only from `resp.Reason`; empty -> `"nib task failed"`. | Prefer `receipt.ErrorMessage` when present, then `resp.Reason`; node/run errors use scrubbed message; fallback only when both empty. | Existing canceled/succeeded handling unchanged; ACK/retention/pin semantics unchanged. | `RunActor` terminal adoption tests, `diverge_runtime_test`, server/run integration. |
| 11 | `internal/cli/server_cmd.go` — `newEmbeddedNibWorker`, `newEmbeddedSofaWorkerExecutor` | Embedded executor `LookupEnv` only set for `PluginDir` and returns `SOFA_PLUGIN_DIR`; harness env refs unresolved. | Keep plugin-dir override; runtime lookup falls through to resolved `harness_env` secrets from `configBackedSecretResolver` (ConfigActor + OS env). | No new plaintext path; ConfigActor/OS env authorization unchanged (`embeddedSecretAuthorizer`). | `sofa` embedded `--dev` server wiring and tests. |

## Blast Radius & Safety Net

Coverage will be pinned with targeted tests before each edit:

1. Scope tests in `nib/model/task_test.go` and `nib/worker/secrets/resolver_test.go`.
2. Bridge tests in `internal/actor/run/nib_task_bridge_test.go`.
3. Executor tests in `internal/worker/runner/sofa_worker_executor*_test.go`
   (harness env resolution, inline provider rehydration, TaskSpec zero-plaintext,
   redaction of secret errors).
4. Worker tests in `nib/worker/*_test.go` (normalize/scrub/log/CompleteTaskReq).
5. Task actor domain tests in `nib/actor/task/domain/domain_test.go`.
6. RunActor adoption tests in `internal/actor/run/nib_terminal_ack_test.go`.

## Complexity Tracking

No constitution exceptions. All three changes are additive and confined to the
existing task dispatch, secret resolution, provider hydration, terminal receipt,
and RunActor adoption seams.

## Old-Path Parity Table

| Seam (prior path) | Old-path behavior (frozen baseline before Issue #102) | Current regression | Parity requirement for this repair |
| --- | --- | --- | --- |
| `internal/actor/run/run_actor.go:5733` -> `internal/actor/run/nib_task_bridge.go:620` `nibSecretRefs` | `ExtractNodeEnvRefs` returns a combined list (harness, MCP, external tool, sandbox nesting, source, provider refs). `nibSecretRefs` mapped every `RequiredEnvKeys` entry to `redact_only`; credential refs were independently scoped to Git/LLM. | All `RequiredEnvKeys` are promoted to `harness_env`, exposing sandbox/MCP/tool refs that no selected harness declares. | Keep `RequiredEnvKeys` as `redact_only` by default; emit `harness_env` only for host refs declared by the effective work/QC/expert harness configuration. Preserve Git `git_cred_helper` and LLM `llm_proxy` scopes and mixed-ref dispatch behavior. |
| `internal/actor/run/nib_task_bridge.go:659` `appendNibSecretRef` | Duplicate refs with the same name/source were accepted only for the same scope or `redact_only`; upgrading `redact_only` to a credential scope was allowed, and distinct credential scopes conflicted. | Equal-ranked `git_cred_helper` and `llm_proxy` refs now return early because `incomingRank <= existingRank`, silently dropping the second scope. | Keep same-scope deduplication and lower->credential upgrade, but reject any distinct credential scopes for the same name/source (including Git/LLM collisions). |
| `internal/worker/runner/sofa_worker_executor.go:1647` -> `internal/worker/runner/plan_provider_rehydrate.go:16` | Inline provider credentials were stripped from `TaskSpec` and never rehydrated; active provider lookup used the payload provider catalog keyed by exact address/name aliases. | `collectPlanProviderCatalog` inserts canonical, local address, and simple-name aliases into one map while recursively walking every module; a child local alias can overwrite a root canonical provider and cross-inject credentials. | Build the verified catalog by canonical provider identity and resolve aliases in the same module context as the selected payload provider. Keep inactive providers absent and explicit `*_ref` precedence intact. |
| `nib/worker/execute.go:56` `normalizeOutcome` / `sanitizeOutcomeError` | Executor errors were only logged/hashed; no bounded `ErrorMessage` reached terminal receipts. | `ResolvedSecrets.Scrub` uses the global redactor that drops patterns shorter than four bytes, so accepted 1-3 byte secrets survive failure log and `CompleteTaskReq.ErrorMessage` persistence. | Failure diagnostics must use strict secret scrubbing (including accepted short values and their derived shapes) before logging or persistence; any value that cannot be scrubbed must suppress the diagnostic. |

## QC Rework Round 1 — Old-Path Parity Table

| # | Touched seam | Old path / behavior | New path / behavior | Compatibility & invariants | Blast radius / callers |
|---|---|---|---|---|---|
| QC-001 | `internal/actor/run/nib_task_bridge.go` `RequiredEnvKeys` mapping | `RunActor` passes `ExtractNodeEnvRefs`, which aggregates every plan collector (sandbox nesting, MCP, external tool, action, harness), and the bridge promotes every key to `harness_env`. Sandbox-only refs lose `redact_only`. | Keep the combined `ExtractNodeEnvRefs` key set for non-harness redaction, but derive `harness_env` exposure from the selected work/QC/expert harness `env_refs` only; remaining combined keys stay `redact_only`. | Harness refs remain runtime-readable; sandbox/MCP/external/action refs remain redacted-only; explicit credential refs retain their stronger scope. | `run_actor.go` worker/QC task requests, `NibTaskBridge`, `nib/worker/secrets` resolution, and runner secret registration. |
| QC-002 | `internal/actor/run/nib_task_bridge.go` `appendNibSecretRef` | Equal-ranked `git_cred_helper` and `llm_proxy` scopes deduplicated via `incomingRank <= existingRank`, silently dropping the LLM ref. | Deduplicate equal scopes and weaker incoming scopes over stronger existing scopes, but reject distinct credential scopes for the same logical ref. | Git/LLM conflict fails task construction as before; intended weaker-scope deduplication remains. | `nibSecretRefs`, `BuildWorkerTaskSpec`, and provider secret lookup. |
| QC-003 | `internal/worker/runner/plan_provider_rehydrate.go` provider catalog | Canonical, local address, and simple-name aliases share one map; a child provider alias can overwrite the root canonical key. | Index verified providers by canonical identity and resolve active payload refs in the same module context as the selected provider; match aliases without allowing cross-module overwrite. | Duplicate names across modules cannot cross-inject credentials; inactive credentials remain absent; explicit `*_ref` precedence unchanged. | `prepareRun`, `materializeTaskBundle`, `rehydrateVerifiedProviderCredentials`, provider resolution. |
| QC-004 | `nib/worker/execute.go` failure diagnostics | `ResolvedSecrets.Scrub` uses the global redactor, which intentionally drops 1-3 byte patterns, allowing short accepted secrets into logs and `CompleteTaskReq.ErrorMessage`. | Add strict failure-diagnostic scrubbing for all accepted values (including short values) before logging or durable completion; if a diagnostic cannot be safely scrubbed, suppress it. | Raw accepted secrets never appear in logs, completion payloads, or terminal receipts; normal bounded UTF-8 normalization remains. | `normalizeOutcome`, `sanitizeOutcomeError`, `logTaskFailure`, `settleTask`, `nib/actor/task` receipt persistence. |

## QC Rework Round 2 — Old-Path Parity Table

| # | Touched seam | Old path / behavior | New path / behavior | Compatibility & invariants | Blast radius / callers |
|---|---|---|---|---|---|
| QC-003 | `internal/worker/runner/plan_provider_rehydrate.go` canonical catalog and payload lookup | The verified index stored all aliases in one map, and rehydration merged a credential into whichever payload key the ref resolved to, even when a child module's local alias had overwritten that key's config. | Verified canonical entries are first-wins; child-module canonical addresses are normalized under their module prefix so an unscoped child declaration cannot claim the root canonical key; active refs are resolved in payload module context; rehydration prefers the canonical catalog config and writes the merged config to both the lookup key and canonical key; module-scoped compatibility aliases (including simple names) are resolved. | Root workers retain their own credential and endpoint regardless of child visit order or unscoped child canonical addresses; duplicate module names cannot cross-inject; inactive providers remain credential-free; explicit `*_ref` precedence unchanged. | `rehydrateVerifiedProviderCredentials`, `collectVerifiedProviderIndex`, `providerNodeAddresses`, `resolveVerifiedProviderCanonical`, `prepareRun`. |
| QC-005 | `nib/worker/execute.go` `scrubOutcome` | Strict redaction was applied to `OutcomeDigest` and every `ArtifactRef` field on all completions, so an accepted 1-3 byte secret such as `a` corrupted valid blob keys, artifact digests, and outcome digests. | Strict scrubbing is limited to failure diagnostics; artifact metadata and outcome digests always receive normal redaction first, and only conventional hash-length digest shapes are exempt from strict scrubbing on failed outcomes. Successful artifact refs and digests preserve short-pattern stability. | Successful artifact refs and digests remain byte-for-byte valid; long leaked secrets are still scrubbed from metadata and unverified hex digests; normal bounded UTF-8 error normalization remains. | `normalizeOutcome`, `scrubOutcome`, `isOpaqueDigest`, `settleTask`, `CompleteTaskReq`. |
| QC-006 | `internal/worker/runner/sofa_worker_executor.go` `emitWorkerOutcome` | `sofa.worker.outcome` serialized raw `FailureReason`, `FallbackReason`, `PauseReason`, `ResultJSON`, and `DecisionRequest` and only applied the normal redactor, which ignores 1-3 byte secrets. | Failure-bearing event fields are strict-scrubbed before marshaling; `ResultJSON` is decoded with `UseNumber`, only string values are strict-scrubbed, and object keys/numbers/booleans/nulls/arrays retain their JSON schema. If a strict scrubber is unavailable and short redaction values exist, diagnostics are suppressed. Artifacts and computed digests stay stable identifiers. | Persisted/forwarded outcome events never contain accepted short inline or resolved secrets in diagnostic strings; successful `ResultJSON` object/array/number/boolean/null schema is preserved; returned `Outcome.ErrorMessage` and terminal receipts remain strictly scrubbed. | `settleRun`, `emitWorkerOutcome`, `scrubJSONRawMessage`, `scrubStrictSecretMessage`, `scrubDecisionRequestStrict`, task event sink. |
| QC-006 | `nib/redact/redactor.go` `derivePatternsWithMinBytes` | Only multiline secrets registered JSON-escaped forms, so single-line accepted values with quotes, backslashes, control characters, or Go JSON HTML escapes (`\u003c`) could survive in JSON-encoded `ResultJSON` as `\uXXXX`/escaped text. | Register Go JSON-escaped `jsonEscapedSingleLine(secret)` for single-line secrets alongside the raw, base64, and URL-escaped forms. | Existing raw/encoded patterns and placeholder preservation stay unchanged; JSON-encoded failure result fields cannot leak short accepted values. | `redact.New`, `redact.NewStrict`, `Redactor.Merge`, `scrubStrictRawMessage`, and all log/event redaction callers. |

## QC Rework Round 2b — Old-Path Parity Table

| # | Touched seam | Old path / behavior | New path / behavior | Compatibility & invariants | Blast radius / callers |
|---|---|---|---|---|---|
| QC-007 | `internal/actor/run/nib_task_bridge.go` `buildWorkerNibRequest`, `selectedNibHarnessEnvKeys`, `nibSecretRefs` | `RequiredEnvKeys` came from the static plan scan and `nibSecretRefs` only granted `harness_env` for keys present in that combined scan, so a deferred workers list whose harness ref the scan could not recover lost `harness_env`. | Selected work/effective-QC/duo-expert harness env refs are collected independently from the effective harness catalog and emitted as `HarnessEnvKeys`; `nibSecretRefs` grants them `harness_env` even when absent from the static scan, while scan-only/unrelated keys remain `redact_only`. Credential collision checks and scope deduplication are unchanged. | Deferred workers inputs retain authorized harness env refs; unselected harness/sandbox/MCP/tool refs never gain `harness_env`; no plaintext enters `TaskSpec`; nil `LookupEnv` still resolves via `ValuesForScope`. | `NibTaskRequest`, `buildWorkerNibRequest`, `nibSecretRefs`, `BuildWorkerTaskSpec`, `executorSecretLookup.runtimeLookup`. |
| QC-008 | `internal/worker/runner/sofa_worker_executor.go` `scrubJSONRawMessage`, `scrubJSONValue`, `scrubStrictRawMessage` | Byte-oriented strict scrubbing ran over serialized `ResultJSON`, replacing matches in JSON syntax/scalars and wrapping invalid JSON into a single string; equivalent JSON string encodings were not normalized before scrubbing. | `ResultJSON` is decoded with `json.Decoder`/`UseNumber`; strict scrubbing runs only on decoded string values; object keys and scalar/container types are re-marshaled unchanged; equivalent literal/escaped string forms decode to the same value before scrubbing. | Successful result objects retain schema and numeric/boolean/null/array types while string diagnostics are scrubbed; failed diagnostic strings cannot leak via JSON-escaped forms; invalid/non-JSON fallback remains fail-safe. | `emitWorkerOutcome`, `scrubStrictRawMessage`, `scrubRawMessage`, harness event payloads. |
| QC-009 | `internal/worker/runner/sofa_worker_executor.go` `harnessEventPayloadFor`, `harnessEventDiagnosticText` | Forwarded harness events scrubbed `ErrorMessage` and warning/error `Text` only with the ordinary redactor, which ignores 1-3 byte accepted secrets. | `ErrorMessage` is always strict-scrubbed; warning/subagent-failed/gatekeeper-failure and any error-bearing event strict-scrubs `Text` while ordinary content remains ordinary-scrubbed; when strict scrubbing is unavailable and short redaction values exist, unsafe diagnostics are suppressed. | Forwarded harness warning/error events never contain accepted short inline or resolved secrets; ordinary assistant content is unchanged; non-diagnostic events keep ordinary redaction behavior. | `forwardHarnessEvents`, `harnessEventPayloadFor`, `harnessEventDiagnosticText`, `nib/session` watchdog warning emission. |
| QC-010 | `nib/worker/execute.go` `scrubOutcome`, `isOpaqueDigest` | `isOpaqueDigest` treated any hex string as a trusted digest regardless of length/provenance, so arbitrary executor-supplied hex text could bypass redaction before terminal persistence. | Ordinary `ResolvedSecrets.Scrub` always runs on `OutcomeDigest` and `ArtifactRef.{Name,BlobKey,Digest}`; the failed-outcome strict-scrub exemption only recognizes conventional hash lengths (and matching algorithm prefixes) after ordinary redaction. | Long hex-valued secrets are redacted from unverified executor digests and artifact digests in `CompleteTaskReq`; genuine computed hash digests and successful identifiers remain stable under accepted short patterns. | `scrubOutcome`, `isOpaqueDigest`, `settleTask`, `CompleteTaskReq`, terminal receipt persistence. |

## QC-011 Scope Conflict Resolution

QC-011 reported two unrelated edits: MCP session-lifecycle changes/tests and a
mode change on `tests/chaos/fixtures/nvidia-smi.sh`.

- **MCP session lifecycle**: fully removed. `internal/mcpserver` matches the
  pre-Issue-#102 baseline `dd01229` (`git diff --summary dd01229 -- internal/mcpserver`
  is empty).
- **Chaos GPU fixture mode**: restored to `100755` (content blob unchanged at
  `081da9ce`). The committed baseline test
  `tests/chaos/fixtures_test.go:33-38` (`TestNVIDIASMIStubIsEightLinesAndNoBackdoor`)
  requires `tests/chaos/fixtures/nvidia-smi.sh` to have an executable bit so the
  read-only `/usr/local/bin/nvidia-smi` Compose mount can run it, while baseline
  commits `f52c267` and `dd01229` committed the file as `100644`. Issue #102
  changes `nib/worker/executor/spi.go`, `nib/model/task.go`, and
  `nib/actor/task/types.go`, which places `tests/chaos` in the reverse-dependency
  closure of `scripts/check-go-quality.go`. With mode `100644`,
  `go run ./scripts/check-go-quality.go` fails
  `TestNVIDIASMIStubIsEightLinesAndNoBackdoor`; with `100755` it passes. Keeping
  `100644` is therefore inconsistent with the committed chaos test and the
  mandatory green `go_quality` gate, so the executable bit is a minimal baseline
  correction rather than gate stabilization.

### Old-Path Parity Table — QC-011 fixture correction

| Seam | Old path / behavior | New path / behavior | Compatibility & invariants | Blast radius / callers |
| --- | --- | --- | --- | --- |
| `tests/chaos/fixtures/nvidia-smi.sh` mode | Baseline `dd01229` has blob `081da9ce` mode `100644`, but `tests/chaos/fixtures_test.go:33-38` rejects non-executable fixtures and `tests/chaos/compose.yaml:175,226` mounts the file as `/usr/local/bin/nvidia-smi:ro`. | Restore mode `100755` with the exact baseline blob and content unchanged. | `TestNVIDIASMIStubIsEightLinesAndNoBackdoor`, `TestNVIDIASMIStubHealthyOutputParses`, and `TestNVIDIASMIStubFaultDegradesCardHealth` pass; the Compose-mounted stub is directly executable; no production Go code changes. | `tests/chaos/fixtures_test.go`, `tests/chaos/compose.yaml`, and the incremental `go_quality` reverse-dependency closure that includes `tests/chaos`. |

## Old-Path Parity Table — QC-012 through QC-019

| Seam | Old path / behavior | New path / behavior | Compatibility & invariants | Blast radius / callers |
| --- | --- | --- | --- | --- |
| Forwarded harness/assistant/tool events | `forwardHarnessEvents` forwards `harnessEventPayloadFor` with normal `Scrub` for text/arguments/result and downstream `scrubbingEventSink` uses ordinary `ResolvedSecrets.Stream()` (drops 1-3 byte secrets). | Assistant text, tool argument summaries, and decoded structured argument/result strings use strict redaction for accepted short values through the final flush; JSON types and split-chunk streaming stay intact; redact-only values stay non-exposed. | No accepted harness/env or inline provider credential appears in serialized events; ordinary non-secret content remains readable; `redact_only` still rejects exposure. | `internal/worker/runner/sofa_worker_executor.go` (`forwardHarnessEvents`, `harnessEventPayloadFor`, `scrubJSONRawMessage`), `nib/worker/events.go`, `nib/worker/secrets`, `nib/harness/runtime` tool summaries. |
| Provider proxy requirement and per-session auth routing | `prepareRun` collects provider refs from the entire catalog and fails without a proxy; `llmProxySessionLauncher` forces the virtual token into every opened session, replacing inline work auth when another role is ref-backed. | Proxy is required only for active referenced providers; inline auth is preserved per session while ref-backed sessions keep the gateway virtual token; dispatch/runtime lookup/proxy share the same active provider selection. | Inactive catalog refs do not block inline-only workers; active refs still fail closed without a proxy; mixed inline work/ref QC retains each role's intended auth; no plaintext in `TaskSpec`/Dapr state. | `internal/worker/runner/sofa_worker_executor.go` (`prepareRun`, `llmProxySessionLauncher`, `llmProxyOpener`, `executorSecretLookup`), `nib/harness/runtime/llm_proxy.go`, `nib/worker/llm_proxy.go`, dispatch bridge. |
| Verified provider resolution and headers | `resolveVerifiedProviderCanonical` checks child-module aliases before exact canonical addresses and rehydration can write to both payload and canonical keys; `mergeInlineProviderCredentials` returns before restoring independent sensitive headers when an API-key/bearer ref is set. | Explicit qualified canonical references win over local aliases; module-local lookup remains for unqualified refs; writes only target matching catalog entries; primary auth stays ref-gated while sensitive headers restore and register independently. | Root/child same-name provider selections retain only their own credentials; referenced auth is not overridden; independent sensitive headers match runtime behavior and are scrubbed; serialized task payload remains secret-free. | `internal/worker/runner/plan_provider_rehydrate.go` (`resolveVerifiedProviderCanonical`, `rehydrateVerifiedProviderCredentials`, `mergeInlineProviderCredentials`), `internal/worker/runner/sofa_worker_executor.go`. |
| Strict redaction marker and multiline JSON encodings | `ScrubStrict` splits on `Placeholder` before matching (so a registered value containing literal marker text survives), and multiline patterns only register HTML-escaping JSON output after `SetEscapeHTML(false)` was removed. | Whole registered patterns, including those containing literal `Placeholder` text, match before placeholder protection; placeholder protection stays idempotent; both HTML-escaped and unescaped JSON multiline forms are registered. | Failure logs/completion/receipts never retain marker-bearing secrets; existing placeholders are preserved; both JSON encoders collapse multiline secrets to one placeholder. | `nib/redact/redactor.go` (`ScrubStrict`, `ScrubStrictStreamPrefix`, `multilinePatterns`, `jsonEscapedSingleLineVariants`, `jsonEscapedSingleLineWithHTML`), `nib/worker/execute.go`, `internal/worker/runner/sofa_worker_executor.go`. |
| UTF-8 repair ordering in outcome normalization | `normalizeOutcome` scrubs before `task.NormalizeErrorMessage` repairs invalid UTF-8, so repair can reintroduce a registered match in the intermediate outcome. | Repair UTF-8 before strict matching, then normalize and bound on a rune boundary to 2048 bytes so no registered match survives. | Intermediate `Outcome.ErrorMessage`, worker logs, `CompleteTaskReq`, terminal receipt, and adopted node/run errors contain no accepted secret; bounds and valid UTF-8 unchanged. | `nib/worker/execute.go` (`normalizeOutcome`, `scrubOutcome`), `nib/actor/task/error_message.go`, `nib/actor/run/nib_terminal_ack.go`. |

## Old-Path Parity Table — Gatekeeper follow-up (non-strict short-secret fallback)

| Seam | Old path / behavior | New path / behavior | Compatibility & invariants | Blast radius / callers |
| --- | --- | --- | --- | --- |
| `scrubStrictSecretMessage` non-strict fallback | Any `SecretAccess` without `SecretStrictScrubber` that reports a 1-3 byte `RedactionValue` blanked every string, including ordinary assistant text that contained no secret. | Non-strict access suppresses only values containing a reported short secret (including derived `redact.NewStrict` encodings); strict-scrubber implementations keep using `ScrubStrict`. | Unrelated ordinary output stays readable; any message carrying an unscrubbable short secret still fails closed to empty; the real `ResolvedSecrets` path is unchanged. | `settleRun` outcome diagnostics, `harnessEventPayloadFor` text/error/tool summaries, `scrubStrictRawMessage` JSON fields, `scrubDecisionRequestStrict`, and `scrubStrictStrings`/`scrubStrictOptionHints`. |
