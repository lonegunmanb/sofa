# Contract: Secret-Key Propagation and Daemon Scrubbing

**Feature Directory**: `specs/068-streaming-and-persisted-log-secret-redaction/`

## S1 — `ConfigActor.ResolveForNode`

```go
type ResolveForNodeResp struct {
    Values      map[string]string `json:"values,omitempty"`
    MissingKeys []string          `json:"missing_keys,omitempty"`
    SecretKeys  []string          `json:"secret_keys,omitempty"`
}
```

| Guarantee | Detail |
| --- | --- |
| PC-1 | `Values` and `MissingKeys` unchanged for every input (byte-identical JSON) |
| PC-2 | `key ∈ SecretKeys` ⇔ `key ∈ Values` ∧ `IsSecret` in the `Runs[runID]`, `Namespaces[normalize(ns)]` or `Global` bucket |
| PC-3 | `RunOverrides`-supplied values are listed only when the same key is flagged secret in one of those buckets; a key that exists **only** in `RunOverrides` is never listed |
| PC-4 | keys absent from `Values` are never listed |
| PC-5 | output is ascending and de-duplicated |
| PC-6 | `resolveOne` precedence (`RunOverrides → Runs → Namespaces → Global`) is untouched; secrecy is decided by a separate read-only helper |

Scope cases that must hold:

| Run | Namespace | Global | RunOverrides | Listed? |
| --- | --- | --- | --- | --- |
| secret | — | — | — | yes |
| — | secret | — | — | yes |
| — | — | secret | — | yes |
| — | non-secret value | secret | — | **yes** (any-scope) |
| secret | — | — | value supplied | **yes** |
| — | — | — | value supplied, key nowhere else | **no** |
| missing everywhere | | | | no |

## S2 — Wire requests

```go
type StartNodeRequest struct { /* … */ SecretKeys []string `json:"secret_keys,omitempty"` }
type RunMergeCandidateRequest struct { /* … */ SecretKeys []string `json:"secret_keys,omitempty"` }
type ExecuteActionRequest struct { /* … */ SecretKeys []string `json:"secret_keys,omitempty"` }
```

| Producer | Contract |
| --- | --- |
| `NodeActor` | copies `ResolveForNodeResp.SecretKeys`; `nil` when zero required keys (no resolver call) |
| `MergeActor` | copies `ResolveForNodeResp.SecretKeys`; `nil` when zero required keys |
| `RunActor.buildAfterStepRequest` | sorted, de-duplicated union of all `EnvRefs` **values and names** and every non-empty `SourceCredentials[*].TokenRef` / `.SSHKeyRef` |

`omitempty` means the field disappears from the wire when empty, preserving existing payload
shape for requests without secrets.

## S3 — Daemon redactor construction

```go
func buildRequestRedactor(
    secretKeys []string,
    resolvedEnv map[string]string,
    auth git.AuthConfig,
    providers map[string]provider.Config,
) *redact.Redactor
```

Collected values, in order of contribution:

1. `resolvedEnv[k]` for every `k` in `secretKeys`;
2. `resolvedEnv[*auth.TokenRef]` and `resolvedEnv[*auth.SSHKeyRef]` — **even if those keys are
   absent from `secretKeys`**;
3. for each provider: inline `APIKey` / `BearerToken` when non-nil, and
   `resolvedEnv[*APIKeyRef]` / `resolvedEnv[*BearerTokenRef]` when the ref pointer is non-nil.

Nil maps/pointers contribute nothing. Short/blank values are discarded downstream by
`redact.New`.

## S4 — Scrub boundaries

| Boundary | Contract |
| --- | --- |
| `nodeLogPipeline.Emit` | `logEv.Text` and `logEv.Error` scrubbed **before** `PubSub.PublishEvent` and **before** `json.Marshal`; therefore streaming records, the `.jsonl` file and the `BlobStore` object are identical and scrubbed |
| `NodeOutcomeReport` | `Outcome.FailureReason`, `.FallbackReason`, `.PauseReason`, `.ResultJSON`, `ErrMessage` scrubbed before `ReportNodeOutcome` |
| `MergeOutcomeReport` | `Result.FailureReport`, `ErrMessage`, and `GatekeeperFailure.Name`, `.Command[*]`, `.DirtyFiles[*]`, `.Stdout`, `.Stderr` scrubbed before `ReportCandidateResult` |
| `ExecuteAction` | returned error scrubbed **only when the text changed**, so unchanged errors keep identity; `UpdatedURL`, `UpdatedBranch`, `UpdatedSHA` scrubbed; typed `Output` untouched |
| Nil redactor | every boundary is an exact no-op |

Placeholder: `[redacted]` (lowercase) everywhere in this layer. `internal/action/runtime`'s
`[REDACTED]` output is out of scope and unmodified.
