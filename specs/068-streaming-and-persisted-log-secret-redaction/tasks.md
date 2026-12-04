# Tasks: Known-Secret Redaction for Streaming Logs, Persisted JSONL and Failure Reports

**Feature Directory**: `specs/068-streaming-and-persisted-log-secret-redaction/`

**Prerequisite**: `specs/068-streaming-and-persisted-log-secret-redaction/{spec.md,research.md,data-model.md,contracts/redactor.md,contracts/secret-keys-propagation.md,quickstart.md,checklists/requirements.md,plan.md}`

Legend: every story lists failing test tasks **before** implementation tasks (Constitution II).
Each RED task records the verbatim failure reason observed before the implementation existed.
RED output is recorded under `RED evidence` and filled in from the actual run.

## Story 1 — `internal/redact`

### Tests first (RED)

- [x] T1.1 `internal/redact/redactor_test.go` (black-box `package redact_test`):
      `TestPlaceholder` (`Placeholder == "[redacted]"`), `TestScrubNilAndEmpty`
      (`New(nil)` / `New([]string{})` / nil receiver pass-through), `TestScrubShortSecrets`
      (`"yes"`, `"1"`, `"dev"` untouched), `TestScrubOverlappingKeepsNoSuffix`
      (`sk-abc` + `sk-abcdef1234` → `def1234` absent), `TestScrubPrefixOnly`.
- [x] T1.2 `redactor_test.go`: `TestScrubGitBasicBase64` (all four
      `x-access-token:`/`oauth2:`/`:`/`<s>:` Base64 forms) and `TestScrubURLEscaped`
      (`url.QueryEscape` / `url.PathEscape` forms).
- [x] T1.3 `redactor_test.go`: `TestScrubMultilinePrivateKey` — whole OpenSSH key, CRLF form,
      JSON-escaped single-line `\n` form and each base64 body line become `[redacted]` while
      `-----BEGIN …-----` / `-----END …-----` markers remain.
- [x] T1.4 RED run: `go test ./internal/redact -count=1` — **RED evidence**: recorded below.

### Implementation

- [x] T1.5 `redactor.go`: `Placeholder`, `Redactor`, `New`, `Scrub`; blank/short filtering,
      de-duplication, strictly descending byte-length sort with lexicographic tie-break,
      single `strings.Replacer`, derived Git Basic Base64 + URL-escaped + multi-line patterns.
- [x] T1.6 GREEN run: `go test ./internal/redact -count=1`.

## Story 2 — `ConfigActor.ResolveForNode` SecretKeys

### Tests first (RED)

- [x] T2.1 `internal/actor/config/actor_test.go` (`package config_test`, reusing
      `newTestConfigActor` / `memoryStateManager` from `config_test.go`):
      `TestResolveForNodeSecretKeys` — normal env not listed; Global/Namespace/Run secret
      listed; Global secret overridden by non-secret Namespace value still listed; secret key
      whose value comes from `RunOverrides` still listed; missing key not listed; duplicate
      requested keys yield one sorted entry.
- [x] T2.2 RED run: `go test ./internal/actor/config -run TestResolveForNodeSecretKeys -count=1`
      — **RED evidence**: recorded below.

### Implementation

- [x] T2.3 `internal/actor/config/types.go`: add
      `SecretKeys []string \`json:"secret_keys,omitempty"\`` to `ResolveForNodeResp`.
- [x] T2.4 `internal/actor/config/actor.go`: populate `SecretKeys` in `ResolveForNode` using a
      read-only `isSecretInAnyScope(ns, runID, key)` helper; sort ascending and de-duplicate;
      `resolveOne` untouched.
- [x] T2.5 GREEN run: `go test ./internal/actor/config -count=1`.

## Story 3 — Request propagation (node / merge / run actors)

### Tests first (RED)

- [x] T3.1 `internal/worker/daemon` struct fields first? No — RED comes from assertions:
      `internal/actor/node/node_test.go` and `internal/actor/merge/merge_test.go` extend the
      fake config resolvers to return `SecretKeys` and assert the captured
      `daemon.StartNodeRequest.SecretKeys` / `daemon.RunMergeCandidateRequest.SecretKeys`.
- [x] T3.2 `internal/actor/run/after_chain_redact_internal_test.go` (new internal test) unit
      test for the derivation helper; `internal/actor/run/run_actor_test.go` action-dispatch
      assertions on `daemon.ExecuteActionRequest.SecretKeys` covering `EnvRefs` values/names and
      `SourceCredentials` refs.
- [x] T3.3 RED run:
      `go test ./internal/actor/node ./internal/actor/merge ./internal/actor/run -count=1`
      — **RED evidence**: recorded below.

### Implementation

- [x] T3.4 `daemon.go` (struct fields only): `SecretKeys []string
      \`json:"secret_keys,omitempty"\`` on `StartNodeRequest`, `RunMergeCandidateRequest`,
      `ExecuteActionRequest`.
- [x] T3.5 `internal/actor/node/actor.go`: capture `resResp.SecretKeys`, extend
      `buildDaemonStartNodeRequest(spec, epoch, claim, resolvedEnv, secretKeys)`.
- [x] T3.6 `internal/actor/merge/actor.go`: capture `resResp.SecretKeys`, extend
      `buildRunMergeCandidateRequest(actorID, ticket, claim, resolvedEnv, secretKeys)`.
- [x] T3.7 `internal/actor/run/after_chain.go`: `afterStepSecretKeys(envRefs, creds)` helper +
      `req.SecretKeys` in `buildAfterStepRequest`.
- [x] T3.8 GREEN run:
      `go test ./internal/actor/node ./internal/actor/merge ./internal/actor/run -count=1`.

## Story 4 — `WorkerDaemon` scrubbing

### Tests first (RED)

- [x] T4.1 `daemon_test.go`: node log event with `EventToolShellOutput` `Text` and
      `ErrorMessage` containing a `ResolvedEnv` secret, the Git Basic Base64 form and an inline
      provider API key — assert zero plaintext in `fakePubSub` records, zero plaintext in the
      `NodeLogBlobKey` JSONL blob, `[redacted]` present, and a non-secret value surviving.
- [x] T4.2 `daemon_test.go`: gatekeeper failure `Stdout`/`Stderr` plus merge `FailureReport` /
      `ErrMessage` containing secrets — assert the `fakeMergeReporter` report has zero plaintext
      and `[redacted]`; node `FailureReason` and executor error containing secrets — assert the
      `fakeNodeReporter` report scrubbed.
- [x] T4.3 `daemon_test.go`: `ExecuteAction` `git_push` with
      `fakeActionGitAdapter.pushErr = errors.New("push failed: "+secret)` and
      `EnvRefs`/`SecretKeys` referencing it — assert the returned error contains `[redacted]`
      and not the plaintext.
- [x] T4.4 RED run: `go test ./internal/worker/daemon -count=1` — **RED evidence**: recorded
      below.

### Implementation

- [x] T4.5 `daemon.go`: `buildRequestRedactor(secretKeys, resolvedEnv, auth, providers)`.
- [x] T4.6 `daemon.go`: `logPipelineConfig.Redactor` + `Emit` scrubbing `Text`/`Error` before
      PubSub and `json.Marshal`.
- [x] T4.7 `daemon.go`: `runNodeTask` scrubs `FailureReason`, `FallbackReason`, `PauseReason`,
      `ResultJSON`, `ErrMessage`.
- [x] T4.8 `daemon.go`: `runMergeTask` scrubs `FailureReport`, `ErrMessage` and every
      `GatekeeperFailure` string field.
- [x] T4.9 `daemon.go`: `ExecuteAction` scrubs returned errors only when changed, plus
      `UpdatedURL`/`UpdatedBranch`/`UpdatedSHA`; typed `Output` untouched.
- [x] T4.10 GREEN run: `go test ./internal/worker/daemon -count=1`.

## Story 5 — Refactor & gates

- [x] T5.1 Refactor only with all tests green (shared helpers, no behaviour change).
- [x] T5.2 `gofmt -l .` → no output.
- [x] T5.3 `go vet ./...` → pass.
- [x] T5.4 Targeted suite
      (`./internal/redact ./internal/actor/config ./internal/actor/node ./internal/actor/merge ./internal/actor/run ./internal/worker/daemon`)
      → pass.
- [x] T5.5 Full `go test ./... -count=1` → pass.
- [x] T5.6 Confirm only write-set files changed.

## RED evidence

Every implementation task below was written only after the corresponding test failed for the
expected reason. Verbatim excerpts of the observed failures:

### Story 1 — `go test ./internal/redact -count=1`

```
github.com/lonegunmanb/sofa/internal/redact: no non-test Go files in /workspace/internal/redact
FAIL	github.com/lonegunmanb/sofa/internal/redact [build failed]
```

After the first `redactor.go` draft only the CRLF whole-key case still failed (the LF-normalized
form had been registered alone), so the CRLF form was added as a second literal pattern:

```
--- FAIL: TestScrubMultilinePrivateKey/crlf (0.00s)
    expected the whole CRLF key to collapse to one placeholder, got marker + 4 redacted lines
```

### Story 2 — `go test ./internal/actor/config -run TestResolveForNodeSecretKeys -count=1`

```
internal/actor/config/actor_test.go:90:29: resp.SecretKeys undefined (type *config.ResolveForNodeResp has no field or method SecretKeys)
internal/actor/config/actor_test.go:107:29: resp.SecretKeys undefined (type *config.ResolveForNodeResp has no field or method SecretKeys)
FAIL	github.com/lonegunmanb/sofa/internal/actor/config [build failed]
```

### Story 3 — `go vet ./internal/actor/node ./internal/actor/merge ./internal/actor/run`

```
internal/actor/run/after_chain_redact_internal_test.go:25:3: undefined: afterStepSecretKeys
internal/actor/run/after_chain_redact_internal_test.go:32:16: undefined: afterStepSecretKeys
internal/actor/run/after_chain_redact_internal_test.go:35:16: undefined: afterStepSecretKeys
internal/actor/run/after_chain_redact_internal_test.go:47:62: undefined: afterStepSecretKeys
vet: internal/actor/merge/merge_test.go:495:22: first.SecretKeys undefined (type daemon.RunMergeCandidateRequest has no field or method SecretKeys)
vet: internal/actor/node/node_test.go:819:46: rig.workers.startCalls[0].Req.SecretKeys undefined (type daemon.StartNodeRequest has no field or method SecretKeys)
```

### Story 4 — three focused `-run` executions in `./internal/worker/daemon`

```
--- FAIL: TestWorkerDaemon_ExecuteActionRedactsSecretsFromErrorsAndHandOffFields/push_error
    "action action.git_push.push failed after 1 attempt(s): git_push push: push failed: ghp-action-push-token-4242"
        should not contain "ghp-action-push-token-4242"
    "... push failed: ghp-action-push-token-4242" does not contain "[redacted]"
--- FAIL: TestWorkerDaemon_ExecuteActionRedactsSecretsFromErrorsAndHandOffFields/hand-off_fields
    "feat/ghp-action-push-token-4242" should not contain "ghp-action-push-token-4242"
    "feat/ghp-action-push-token-4242" does not contain "[redacted]"
```

```
--- FAIL: TestWorkerDaemon_RedactsSecretsFromNodeLogsAndNodeReport
    the archived JSONL must carry the placeholder
    plaintext secret "ghp-managed-node-token-abc123" leaked into "failed with ghp-managed-node-token-abc123"
    plaintext secret "sk-inline-provider-key-999" leaked into "fallback sk-inline-provider-key-999"
    plaintext secret "eC1hY2Nlc3MtdG9rZW46Z2hwLW1hbmFnZWQtbm9kZS10b2tlbi1hYmMxMjM=" leaked into "paused on eC1hY2Nlc3MtdG9rZW46Z2hwLW1hbmFnZWQtbm9kZS10b2tlbi1hYmMxMjM="
    plaintext secret "ghp-managed-node-token-abc123" leaked into "executor blew up on ghp-managed-node-token-abc123"
```

```
--- FAIL: TestWorkerDaemon_RedactsSecretsFromMergeReport
    plaintext secret "ghp-merge-token-xyz789" leaked into "gatekeeper rejected ghp-merge-token-xyz789"
    plaintext secret "ghp-merge-token-xyz789" leaked into "merge aborted: ghp-merge-token-xyz789"
    plaintext secret "ghp-merge-token-xyz789" leaked into "lint-ghp-merge-token-xyz789"
    plaintext secret "ghp-merge-token-xyz789" leaked into "echo ghp-merge-token-xyz789"
    plaintext secret "ghp-merge-token-xyz789" leaked into "secrets/ghp-merge-token-xyz789.txt"
    plaintext secret "ghp-merge-token-xyz789" leaked into "stdout says ghp-merge-token-xyz789"
    plaintext secret "ghp-merge-token-xyz789" leaked into "stderr says ghp-merge-token-xyz789"
```

### GREEN

```
ok  github.com/lonegunmanb/sofa/internal/redact            0.005s
ok  github.com/lonegunmanb/sofa/internal/actor/config      0.084s
ok  github.com/lonegunmanb/sofa/internal/actor/node        0.025s
ok  github.com/lonegunmanb/sofa/internal/actor/merge       0.025s
ok  github.com/lonegunmanb/sofa/internal/actor/run         0.849s
ok  github.com/lonegunmanb/sofa/internal/worker/daemon     0.454s
```

`gofmt -l .` produced no output, `go vet ./...` passed, and the full `go test ./... -count=1`
suite passed.

## QC Repair Round 1 (QC-001 … QC-004)

Every repair below was driven by a failing test whose verbatim RED output is recorded. The RED
evidence was reproduced by temporarily reverting only the corresponding production change, then
restoring it; the restored tree is the GREEN state listed at the end.

### QC-001 — `ResultJSON` must stay valid JSON and escaped secrets must match

- [x] RED `TestWorkerDaemon_RedactsResultJSONTokens`: reverting the node outcome scrub to a raw
  `redact.Redactor.Scrub` over the serialized bytes fails because the numeric token becomes the
  bare placeholder, destroying the document:

  ```
  --- FAIL: TestWorkerDaemon_RedactsResultJSONTokens
      Error: Should be true
      Messages: ResultJSON = {"exit_code":[redacted],"note":"ok"}
  ```

  The same fixture asserts that a secret containing a quote and a backslash is redacted from its
  JSON-escaped form (`pa\"ss\\word-99`), that the mutated document still decodes, and that a
  secret-free payload serializes byte-identically.

- [x] GREEN `scrubResultJSON` / `scrubJSONValue` in `internal/worker/daemon/daemon.go`: decode with
  `json.Decoder{UseNumber}`, scrub every string, replace any numeric/boolean token whose literal
  text equals a secret with the placeholder **string**, and re-marshal only when something
  actually changed (so secret-free output is byte-identical). Undecodable payloads fall back to
  the textual scrub.

### QC-002 — request-derived `execute_action` decode diagnostics

- [x] RED `TestWorkerDaemon_ExecuteActionRedactsSecretsFromErrorsAndHandOffFields/config_decode_error`:
  the cty decoder echoes offending attribute names, so an unsanitized branch leaks the credential:

  ```
  --- FAIL: .../config_decode_error
      "daemon: execute_action decode config: unsupported attribute \"ghp-action-push-token-4242\"" should not contain "ghp-action-push-token-4242"
      "daemon: execute_action decode config: unsupported attribute \"ghp-action-push-token-4242\"" does not contain "[redacted]"
  ```

- [x] GREEN: both `daemon: execute_action decode config:` and `... decode caller:` branches wrap
  their error with `scrubError(reqRedactor, …)`, matching the executor/encoding branches.

- [x] `…/secret-free_decode_error_unchanged` pins the untouched diagnostic text
  (`daemon: execute_action decode config: unsupported attribute "harmless"`) so `scrubError` keeps
  returning the original error identity and exact message when nothing matches.

### QC-003 — JSON-escaped CRLF private key

- [x] RED `TestScrubMultilineJSONEscapedCRLF` with only the LF-normalized escaped form registered:

  ```
  --- FAIL: TestScrubMultilineJSONEscapedCRLF
      expected: "[redacted]"
      actual  : "-----BEGIN OPENSSH PRIVATE KEY-----\\r\\n[redacted]\\r\\n[redacted]\\r\\n[redacted]\\r\\n-----END OPENSSH PRIVATE KEY-----"
      Messages: the JSON-escaped CRLF key must collapse to a single placeholder
  ```

- [x] GREEN `multilinePatterns` registers `jsonEscapedSingleLine` for **both** the LF-normalized
  and the original text, because a CRLF key serializes with literal `\r\n` while the normalized
  form serializes with `\n`.

- [x] `TestScrubMultilineJSONEscapedLFUnchanged` guards the pre-existing LF behaviour.

### QC-004 — required credential sources and gatekeeper boundary coverage

- [x] RED `TestWorkerDaemon_RedactsSecretsFromMergeReport` now uses `require.Len` plus exact
  per-index assertions, so dropping the populated gatekeeper lists is caught:

  ```
  --- FAIL: TestWorkerDaemon_RedactsSecretsFromMergeReport
      expected: "echo [redacted]"          actual: "echo ghp-merge-token-xyz789"
      expected: "secrets/[redacted].txt"   actual: "secrets/ghp-merge-token-xyz789.txt"
  ```

- [x] `TestWorkerDaemon_RedactsSecretsFromNodeLogsAndNodeReport` additionally streams an
  `EventGatekeeperFailure` whose `Text`/`ErrorMessage` carry the secret, and supplies credentials
  through every independent source: `SecretKeys` + `ResolvedEnv`, `Auth.TokenRef` and
  `Auth.SSHKeyRef` deliberately **absent** from `SecretKeys`, provider `APIKeyRef`,
  `BearerTokenRef`, and an inline `BearerToken`. The test asserts zero plaintext in the PubSub
  records, zero plaintext in the persisted `NodeLogBlobKey` JSONL archive, `[redacted]` present in
  both, and that a non-secret value survives untouched.

- [x] New `…/source_credential_error` subtest drives `github_pr` with **only**
  `SourceCredentials["source.repo"].TokenRef`, no `EnvRefs` and no `SecretKeys`, and asserts the
  adapter error echoing that credential comes back redacted — proving
  `actionRequestRedactor` resolves `SourceCredentials` refs through `d.actionLookupEnv()`.

### GREEN (repair round)

```
ok  github.com/lonegunmanb/sofa/internal/redact            0.004s
ok  github.com/lonegunmanb/sofa/internal/actor/config      0.071s
ok  github.com/lonegunmanb/sofa/internal/actor/node        0.019s
ok  github.com/lonegunmanb/sofa/internal/actor/merge       0.014s
ok  github.com/lonegunmanb/sofa/internal/actor/run         0.799s
ok  github.com/lonegunmanb/sofa/internal/worker/daemon     0.465s
```

`gofmt -l .` produced no output, `go vet ./...` passed, and full `go test ./... -count=1` passed.
No existing assertion was weakened: `TestWorkerDaemon_ExecuteActionToolErrorRedactsEnv` and the
`[REDACTED]` tool-handler path remain untouched.
