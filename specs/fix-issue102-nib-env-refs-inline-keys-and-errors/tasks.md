# Tasks: Issue #102

All test tasks MUST fail before their implementation task and pass afterward.

## Story 1 — Authorized `harness.env_refs` resolution

- [x] T001 [RED] Add `nib/model` tests for `SecretScopeHarnessEnv` validation and
  unknown-scope rejection.
- [x] T002 [RED] Add `nib/worker/secrets` tests proving `ValuesForScope(ScopeHarnessEnv)`
  returns only harness env entries, `ValuesForScope(ScopeRedactOnly)` still
  returns `nil`, and `IsKnownScope(ScopeHarnessEnv)` is true; include
  cross-namespace rejection.
- [x] T003 [GREEN] Add `SecretScopeHarnessEnv` to `nib/model/task.go`,
  `nib/worker/secrets/resolver.go`, and `nib/worker/executor/spi.go`.
- [x] T004 [RED] Add bridge test proving `RequiredEnvKeys` maps to
  `SecretScopeHarnessEnv` without plaintext in `TaskSpec`, and credential scope
  upgrades preserve existing refs.
- [x] T005 [GREEN] Update `internal/actor/run/nib_task_bridge.go` (`nibSecretRefs`,
  `appendNibSecretRef`).
- [x] T006 [RED] Add `SofaWorkerExecutor` tests proving `SOFA_PROXY_URL` and
  `SOFA_NO_PROXY` resolve through `SecretAccess` when `LookupEnv` is nil and
  are registered in the runner redactor; prove `redact_only` is not exposed.
- [x] T007 [GREEN] Update `executorSecretLookup.runtimeLookup` and
  `collectSecretValues` in `internal/worker/runner/sofa_worker_executor.go`.

## Story 2 — Inline provider credentials from verified `.sofaplan`

- [x] T008 [RED] Add `SofaWorkerExecutor` bundle test proving `TaskSpec`/sanitized
  payload contain zero plaintext `api_key`/`bearer_token`/sensitive header
  bytes while verified `bundleDir` rehydration restores inline credentials in
  memory for active providers only and registers them in the redactor; prove
  explicit `api_key_ref`/`bearer_token_ref` wins and inactive providers are not
  injected.
- [x] T009 [GREEN] Extend `materializeTaskBundle` to retain the verified
  `*plan.LoadedArchive` plan, add inline credential rehydration in
  `prepareRun`, and add task redactor value registration.

## Story 3 — Scrubbed failure diagnostics end-to-end

- [x] T010 [RED] Add `nib/worker` tests proving executor error (including
  terminal `FAILED` outcome) yields scrubbed, <=2048-byte valid UTF-8
  `Outcome.ErrorMessage`, logs the scrubbed value, and passes it in
  `CompleteTaskReq`; raw secrets never appear.
- [x] T011 [RED] Add `nib/actor/task/domain` tests proving `CompleteTaskReq.ErrorMessage`
  persists on `TerminalReceipt` and is returned via `GetTaskResp.Terminal`.
- [x] T012 [RED] Add `RunActor` terminal adoption tests proving
  `receipt.ErrorMessage` surfaces in node/run error instead of `"nib task failed"`,
  with fallback only when empty.
- [x] T013 [GREEN] Add `ErrorMessage` to `executor.Outcome`,
  `task.CompleteTaskReq`, `task.TerminalReceipt`; implement scrubbing/bounding
  and worker logging; wire `RunActor` adoption.

## Verification & Artifacts

- [x] T014 Run `gofmt`, `go vet ./...`, targeted tests, `go test -race -count=1`
  on changed packages, `golangci-lint`, and `go run ./cmd/nibboundary ./nib/...`.
- [x] T015 Write `/.sofa/artifacts/summary.md` with `## Production Wiring`
  (exact `file:line` caller) and `## Rerun & Compat Tests` (exact `TestXxx` names).

## QC Rework Round 1

- [x] T016 [RED] Add mixed-ref production dispatch regression proving only
  selected work/QC/expert harness env refs gain `harness_env`, while sandbox,
  MCP, external-tool, and unselected harness refs stay `redact_only`.
- [x] T017 [RED] Add Git/LLM credential-scope collision regressions proving
  distinct credential scopes for one logical secret are rejected in both
  insertion orders while weaker-scope duplicates still deduplicate.
- [x] T018 [RED] Add duplicate-provider-name regressions across root/child
  modules proving canonical identity + module-scoped aliases retain the
  selected provider's own inline credential and never inject inactive ones.
- [x] T019 [RED] Add 1-3 byte accepted-secret regressions proving strict
  failure-diagnostic scrubbing covers worker logs, `CompleteTaskReq`,
  `OutcomeDigest`, `TerminalReceipt`, node state, and run state.
- [x] T020 [GREEN] Implement selected-harness scoping, credential-conflict
  rejection, canonical/module-scoped verified provider indexing, and strict
  failure redaction; remove superseded provider-catalog helpers.

## QC Rework Round 2

- [x] T021 [RED] Add root/child duplicate-provider regressions proving the root
  worker keeps its own credential and endpoint when a child module with the
  same provider name is visited later, and that module-scoped compatibility
  aliases resolve to the correct canonical provider without credentialing
  inactive providers.
- [x] T022 [GREEN] Make verified canonical entries first-wins, resolve active
  payload refs in module context, and rehydrate the canonical catalog config
  into both canonical and lookup keys.
- [x] T023 [RED] Add 1-byte accepted-secret regressions proving successful
  `OutcomeDigest` and `ArtifactRef` fields remain byte-for-byte valid through
  `scrubOutcome` and the full worker `CompleteTaskReq` path.
- [x] T024 [GREEN] Limit strict scrubbing to failure diagnostics; use normal
  redaction for artifact metadata and outcome digests, constrain the
  failed-outcome opaque-digest exemption to conventional hash lengths, and
  strict-scrub only free-form failed digests.
- [x] T025 [RED] Add adversarial event-sink regressions proving short inline
  and resolved secrets never appear in a serialized `sofa.worker.outcome`
  event (including `FailureReason`, `ResultJSON`, `PauseReason`,
  `FallbackReason`, and `DecisionRequest`, including JSON-escaped single-line
  values and Go JSON HTML escapes such as `\u003c`), and that unscrubbable
  diagnostics are suppressed fail-closed with an empty diagnostic.
- [x] T026 [GREEN] Strictly scrub failure-bearing outcome event fields in
  `emitWorkerOutcome`, register JSON-escaped single-line secret forms in
  `nib/redact` (including Go JSON HTML escapes), and fail closed when strict
  scrubbing is unavailable.

## QC Rework Round 2b

- [x] T027 [RED] Add root-before/after-child provider traversal regressions and
  unscoped child-canonical-address regressions proving the root worker always
  retains its own credential and endpoint, while the child receives only its
  own module-scoped credential.
- [x] T028 [GREEN] Normalize child-module provider canonical addresses under
  the module prefix and keep verified canonical entries first-wins with
  module-scoped alias resolution.
- [x] T029 [RED] Add a deferred workers-input dispatch regression proving a
  selected effective harness env ref absent from the static plan scan stays
  `harness_env`, unrelated/unselected refs stay `redact_only`, and executor
  runtime lookup works with nil `LookupEnv`.
- [x] T030 [GREEN] Emit `HarnessEnvKeys` from the selected effective harness
  catalog independently of the static `RequiredEnvKeys` scan while preserving
  scope deduplication and credential-collision rejection.
- [x] T031 [RED] Add successful `ResultJSON` schema regressions with a
  one-digit secret proving object keys, numbers, booleans, nulls, and arrays
  retain their JSON types, plus equivalent literal/Unicode-escaped failure
  string regressions.
- [x] T032 [GREEN] Decode `ResultJSON` with `UseNumber` and strict-scrub only
  decoded string values, re-encoding the original JSON schema.
- [x] T033 [RED] Add forwarded-harness event regressions proving short inline
  and resolved secrets are scrubbed from `ErrorMessage` and warning/error
  `Text`, with fail-closed suppression for an unscrubbable short diagnostic.
- [x] T034 [GREEN] Strict-scrub forwarded harness diagnostic and assistant/tool
  fields while preserving ordinary content; non-strict short-secret fallback
  suppresses only values carrying an unscrubbable secret.
- [x] T035 [RED] Add completion-path regressions proving long hex secrets in
  unverified executor outcome/artifact digests are removed from
  `CompleteTaskReq`, arbitrary short hex text is strict-scrubbed on failure,
  and legitimate computed digests remain stable under short patterns.
- [x] T036 [GREEN] Always apply ordinary redaction to outcome/artifact digests
  and restrict the opaque-digest exemption to conventional hash lengths.
- [x] T037 [GREEN] Remove the unrelated MCP session-lifecycle edits and MCP
  test; keep Issue #102's production changes isolated to the three-story scope.
- [x] T038 [GREEN] Resolve the QC-011/gatekeeper conflict by restoring
  `tests/chaos/fixtures/nvidia-smi.sh` to mode `100755` (baseline blob `081da9ce`
  unchanged), as required by `TestNVIDIASMIStubIsEightLinesAndNoBackdoor` and
  the read-only `/usr/local/bin/nvidia-smi` Compose mount, and record the
  evidence in `plan.md` and `summary.md`.

## QC Rework Round 3

- [x] T039 [RED] Add strict-stream regressions proving accepted 1-3 byte and
  literal-marker secrets are scrubbed across split chunks and flushed tails
  while existing placeholders remain idempotent.
- [x] T040 [GREEN] Implement marker-first `ScrubStrict`, strict prefix/chunk
  streaming in `nib/redact`, and strict `ResolvedSecrets` streaming helpers.
- [x] T041 [RED] Add multiline JSON regressions proving both default
  HTML-escaped and `SetEscapeHTML(false)` multiline encodings collapse to one
  placeholder.
- [x] T042 [GREEN] Register both JSON encoder variants for multiline and
  single-line secret patterns.
- [x] T043 [RED] Add worker event-sink regressions proving short split secrets
  and marker-containing secrets never survive serialized event payloads and
  short map keys are scrubbed.
- [x] T044 [GREEN] Switch the downstream `scrubbingEventSink` to strict
  streaming and strict map-key scrubbing.
- [x] T045 [RED] Add executor regressions proving inactive catalog refs do not
  require a proxy, active refs still fail closed, and mixed inline-work/ref-QC
  keeps inline work auth after the real `ApplyLLMProxyToSession` adapter.
- [x] T046 [GREEN] Scope proxy requirements to active work/QC/expert provider
  refs and apply `SessionConfig.LLMProxy` only to sessions whose materialized
  provider credential is the proxy virtual token.
- [x] T047 [RED] Add verified-provider regressions proving an explicit
  module-qualified reference beats a same-named child alias and an independent
  sensitive header is restored and registered when primary auth is ref-backed.
- [x] T048 [GREEN] Prefer exact module-qualified canonical addresses before
  aliases and restore/register verified sensitive headers independently of
  primary auth refs.
- [x] T049 [RED] Add forwarded harness-event regressions proving short
  authorized values are scrubbed from assistant text, argument summaries,
  decoded tool argument/result strings, and structured errors while JSON types
  survive.
- [x] T050 [GREEN] Strict-scrub forwarded harness event payloads and
  strict-stream downstream fields while preserving JSON types and keeping
  `redact_only` values out of harness env.
- [x] T051 [RED] Add completion/log regressions proving literal-marker secrets
  are scrubbed in worker logs and `CompleteTaskReq`, and UTF-8 repair before
  scrubbing prevents reintroducing the secret in the intermediate outcome.
- [x] T052 [GREEN] Repair UTF-8 before strict scrubbing in worker outcome
  normalization and runner failure diagnostics, then bound on a rune boundary
  to 2048 bytes.
- [x] T053 [GREEN] Remove unused helpers and verify `gofmt`,
  `golangci-lint`, `go run ./cmd/nibboundary ./nib/...`, and focused
  `go test -race` regressions.

## Gatekeeper Follow-up

- [x] T054 [RED] Reproduce the `go_quality` failure in
  `TestHarnessEventPayloadFailsClosedForUnscrubbableShortSecret`: ordinary
  assistant output must survive non-strict short-secret access while
  secret-bearing diagnostics still fail closed.
- [x] T055 [GREEN] Make `scrubStrictSecretMessage` fail closed only when a
  message carries an unscrubbable short secret (including derived encodings),
  preserving unrelated ordinary output and keeping strict scrubbing for
  `SecretStrictScrubber`.
