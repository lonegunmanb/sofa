# Data Model: Redaction Layer

**Feature Directory**: `specs/068-streaming-and-persisted-log-secret-redaction/`

## 1. `internal/redact`

```go
// Placeholder is the exact replacement text.
const Placeholder = "[redacted]"

// Redactor replaces a fixed set of known secret patterns.
type Redactor struct {
    replacer *strings.Replacer // nil when no usable secret was supplied
}

func New(secrets []string) *Redactor        // never returns nil
func (r *Redactor) Scrub(s string) string   // nil-safe, pass-through when empty
```

**Invariants**

| Field | Invariant |
| --- | --- |
| `replacer` | `nil` when the usable pattern count is 0; otherwise one `*strings.Replacer` built from pairs ordered by byte length strictly descending, ties lexicographic ascending |
| pattern set | de-duplicated; excludes blank/short secrets; excludes anything equal to `Placeholder`; includes derived Git Basic Base64, URL-escaped and multi-line forms |

## 2. Pattern derivation table

Given a valid single-line secret `s`:

| Added pattern | Rationale |
| --- | --- |
| `s` | the raw value |
| `base64.StdEncoding("x-access-token:"+s)` | `internal/git/cli.go` HTTPS auth |
| `base64.StdEncoding("oauth2:"+s)` | OAuth-bearer remotes |
| `base64.StdEncoding(":"+s)` | user-relative providers |
| `base64.StdEncoding(s+":")` | token-as-username providers |
| `url.QueryEscape(s)` when ≠ `s` | query strings / error URLs |
| `url.PathEscape(s)` when ≠ `s` | path segments |

Given a multi-line secret `s` (contains `\n` or `\r\n`), additionally:

| Added pattern | Rationale |
| --- | --- |
| `s` | verbatim echo |
| `normalizeCRLF(s)` | CRLF-normalised echo |
| `jsonEscapeSingleLine(s)` | literal `\n` inside a JSON/single-line message |
| every non-empty body line with `len ≥ 4` | line-by-line echo |

Skipped during body-line extraction: lines starting with `-----BEGIN` / `-----END`, and lines
containing `:` (PEM headers such as `Proc-Type:` / `DEK-Info:`).

## 3. `ResolveForNodeResp` (extended)

```go
type ResolveForNodeResp struct {
    Values      map[string]string `json:"values,omitempty"`
    MissingKeys []string          `json:"missing_keys,omitempty"`
    SecretKeys  []string          `json:"secret_keys,omitempty"` // new (068)
}
```

| Rule | Semantics |
| --- | --- |
| membership | `key ∈ SecretKeys` ⇔ `key ∈ Values` ∧ `isSecretInAnyScope(ns, runID, key)` |
| any-scope | `IsSecret == true` in the `Runs[runID]`, `Namespaces[normalized(ns)]` or `Global` bucket |
| RunOverrides-only | never secret (no flag exists for overrides) |
| missing keys | never secret |
| ordering | ascending, de-duplicated |
| `Values` / `MissingKeys` | byte-identical to pre-068 behaviour; `resolveOne` untouched |

## 4. Wire propagation

```go
// daemon.StartNodeRequest
SecretKeys []string `json:"secret_keys,omitempty"`

// daemon.RunMergeCandidateRequest
SecretKeys []string `json:"secret_keys,omitempty"`

// daemon.ExecuteActionRequest
SecretKeys []string `json:"secret_keys,omitempty"`
```

| Producer | Populated from |
| --- | --- |
| `NodeActor` (`buildDaemonStartNodeRequest`) | `ResolveForNodeResp.SecretKeys`; `nil` when no resolver call |
| `MergeActor` (`buildRunMergeCandidateRequest`) | `ResolveForNodeResp.SecretKeys`; `nil` when no resolver call |
| `RunActor` (`buildAfterStepRequest`) | sorted/deduped `EnvRefs` **values and names** ∪ non-empty `SourceCredentials[*].TokenRef` / `.SSHKeyRef` |

## 5. Daemon-side redactor construction

```
buildRequestRedactor(secretKeys, resolvedEnv, auth, providers) *redact.Redactor
```

| Source | Contribution |
| --- | --- |
| `SecretKeys` | `resolvedEnv[k]` for each `k` (when present) |
| `git.AuthConfig.TokenRef` / `.SSHKeyRef` | `resolvedEnv[*ref]` — included even when the ref key is absent from `SecretKeys` |
| `provider.Config.APIKey` / `.BearerToken` | inline value when non-nil |
| `provider.Config.APIKeyRef` / `.BearerTokenRef` | `resolvedEnv[*ref]` when non-nil |

Nil maps and nil pointers contribute nothing.

## 6. Scrub surfaces

| Surface | Fields |
| --- | --- |
| `nodeLogPipeline.Emit` (before PubSub + `json.Marshal`) | `LogEvent.Text`, `LogEvent.Error` |
| `NodeOutcomeReport` | `Outcome.FailureReason`, `Outcome.FallbackReason`, `Outcome.PauseReason`, `Outcome.ResultJSON`, `ErrMessage` |
| `MergeOutcomeReport` | `Result.FailureReport`, `ErrMessage`, `Result.GatekeeperFailure.Name`, `.Command[*]`, `.DirtyFiles[*]`, `.Stdout`, `.Stderr` |
| `ExecuteAction` | returned error (only when changed), `UpdatedURL`, `UpdatedBranch`, `UpdatedSHA`; typed `Output` untouched |
