# Implementation Plan: Known-Secret Redaction

**Feature Directory**: `specs/068-streaming-and-persisted-log-secret-redaction/`

**Blueprint**: `docs/stage6/068-streaming-and-persisted-log-secret-redaction.md`

## Architecture

```
ConfigActor.ResolveForNode
        │  Values + MissingKeys + SecretKeys (any-scope IsSecret)
        ▼
NodeActor ─────────► daemon.StartNodeRequest{SecretKeys}
MergeActor ────────► daemon.RunMergeCandidateRequest{SecretKeys}
RunActor(after) ───► daemon.ExecuteActionRequest{SecretKeys}
        │
        ▼
WorkerDaemon.buildRequestRedactor(SecretKeys, ResolvedEnv, Auth, ModelProviders)
        │
        ├─► nodeLogPipeline.Emit  (Text/Error scrubbed before PubSub + json.Marshal + BlobStore)
        ├─► NodeOutcomeReport     (Failure/Fallback/Pause/ResultJSON via token-aware JSON walk/ErrMessage)
        ├─► MergeOutcomeReport    (FailureReport/ErrMessage/GatekeeperFailure.*)
        └─► ExecuteAction         (executor, output-encoding and Config/Caller decode error text
                                   when changed; UpdatedURL/Branch/SHA)
                                   typed Output untouched
```

## Write set

| File | Change |
| --- | --- |
| `internal/redact/redactor.go` | **new** — `Placeholder`, `New`, `Redactor.Scrub`, pattern derivation |
| `internal/redact/redactor_test.go` | **new** — black-box `package redact_test` |
| `internal/actor/config/types.go` | `ResolveForNodeResp.SecretKeys` |
| `internal/actor/config/actor.go` | `SecretKeys` population + `isSecretInAnyScope` helper |
| `internal/actor/config/actor_test.go` | **new** — `package config_test`, reuses `newTestConfigActor`/`memoryStateManager` |
| `internal/actor/node/actor.go` | capture + propagate `SecretKeys`; extended builder signature |
| `internal/actor/node/node_test.go` | fake resolver returns `SecretKeys`; dispatcher assertions |
| `internal/actor/merge/actor.go` | capture + propagate `SecretKeys`; extended builder signature |
| `internal/actor/merge/merge_test.go` | fake resolver returns `SecretKeys`; dispatcher assertions |
| `internal/actor/run/after_chain.go` | derive `SecretKeys` in `buildAfterStepRequest` |
| `internal/actor/run/run_actor_test.go` | action-dispatch assertions on `SecretKeys` |
| `internal/actor/run/after_chain_redact_internal_test.go` | **new** — unit test for the derivation helper |
| `internal/worker/daemon/daemon.go` | request fields, `buildRequestRedactor`, `scrubResultJSON`/`scrubJSONValue`, `scrubError`, all scrub boundaries |
| `internal/worker/daemon/daemon_test.go` | RED tests for logs, reports, action errors |

## Phases (TDD)

1. **Package `internal/redact`** — RED tests then implementation (no dependencies).
2. **Config actor** — RED `actor_test.go`, GREEN `types.go` + `actor.go`.
3. **Propagation** — RED node/merge/run assertions, GREEN struct fields and builders.
4. **Daemon scrubbing** — RED `daemon_test.go` cases, GREEN `daemon.go`.
5. **Refactor** only with everything green.

## Risks & mitigations

| Risk | Mitigation |
| --- | --- |
| Existing exact-error assertions break | `redactError` keeps the original error value when text is unchanged |
| `[REDACTED]` vs `[redacted]` confusion | New layer uses lowercase only; `internal/action/runtime` untouched; existing test kept as-is |
| Secret-short values corrupting logs | `len < 4` and blank filters in `redact.New` |
| Suffix leakage on overlapping keys | strictly descending byte-length ordering before `strings.Replacer` |
| JSONL and PubSub diverging | both are fed from the same scrubbed `LogEvent` inside `Emit` |
| `ResolveForNode` behaviour drift | `resolveOne` untouched; secrecy from a separate read-only helper |
| `SecretKeys` payload noise | `omitempty` keeps existing wire shape when empty |

## Verification gates

| Gate | Command | Expectation |
| --- | --- | --- |
| Format | `gofmt -l .` | no output |
| Vet | `go vet ./...` | pass |
| Targeted | `go test ./internal/redact ./internal/actor/config ./internal/actor/node ./internal/actor/merge ./internal/actor/run ./internal/worker/daemon -count=1` | pass |
| Full | `go test ./... -count=1` | pass |
| Boundary | `git status --porcelain` inspection (read-only) | only write-set files changed |
