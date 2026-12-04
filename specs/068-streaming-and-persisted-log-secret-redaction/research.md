# Research: Known-Secret Redaction Mechanics

**Feature Directory**: `specs/068-streaming-and-persisted-log-secret-redaction/`

## R1 — Why `strings.Replacer` and not a loop of `strings.ReplaceAll`

`strings.Replacer` is a standard-library, zero-allocation-per-call, trie-based matcher. Its
documented semantics are decisive for this slice:

> Replacements are performed in the order they appear in the target string, without
> overlapping matches; **if several patterns match at the same position, the one that appears
> first in the argument list is used**.

(Go standard library, `strings.NewReplacer`.)

So the *position in the argument list* is the tie-breaker for simultaneous matches at one
offset. A naive `for _, s := range secrets { out = strings.ReplaceAll(out, s, ph) }` has a
different and unsafe failure mode: with `secrets = {"sk-abc", "sk-abcdef1234"}` the short
pattern is processed first and produces `[redacted]def1234`, leaking the tail of the real key.
Re-ordering the slice ascending does not help either, because the leakage depends on which
pattern is *a prefix of the other*, not on the input order.

**Chosen rule (recorded verbatim):** de-duplicate the patterns, then sort with
`slices.SortFunc`-equivalent semantics by **byte length strictly descending**, ties broken
**lexicographically ascending**, then build one `strings.NewReplacer(pairs...)`. Because
`strings.Replacer` prefers earlier arguments at a position, the longest pattern always wins at
every offset, so a full key is replaced exactly once and **no suffix of any key can survive**.

Worked example: `sk-abc` (6 bytes) and `sk-abcdef1234` (13 bytes). Sorted descending, the
replacer receives `sk-abcdef1234` first. At offset 0 both patterns match; the first argument
wins, so the 13-byte key is consumed whole and `def1234` is never emitted. Text containing only
the prefix `sk-abc` still matches, because the replacer continues scanning for later offsets
and falls back to the shorter pattern.

Determinism: the tie-break by lexicographic order makes the output independent of the input
order and of Go map iteration order.

## R2 — Why derived encodings are pre-computed at construction time

The daemon cannot know *how* a secret will be echoed. `internal/git/cli.go` proves the point:
it never passes the raw token to `git` — it builds
`basic := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + token))` and then an
`Authorization: Basic <basic>` header. Three more user:password shapes appear across adapters
(`oauth2:<s>`, `:<s>`, and `<s>:` used by some providers). A log archive that only redacted the
raw token would publish the credential in a form that is trivially decodable.

Therefore `New` derives, **once**, for every single-line secret:

- `base64.StdEncoding` of `x-access-token:<s>`, `oauth2:<s>`, `:<s>` and `<s>:`;
- `url.QueryEscape(s)` and `url.PathEscape(s)` when they differ from `s` (URLs, query strings
  and `%2F`-style path segments appear in Git remote URLs and HTTP errors).

Doing this in the constructor keeps `Scrub` on the hot path O(len(input)) with no per-call
allocation of derived forms, and it keeps the derived set auditable in one place with the
`internal/git/cli.go` reference documented beside it.

## R3 — Multi-line PEM/SSH keys

A private key is simultaneously one string and many lines, and logs are lossy about which form
appears. The slice therefore registers, for any secret containing `\n` or `\r\n`:

1. the original text (a harness echoing a note verbatim);
2. the `\r\n`-normalised text (Windows-generated keys, CRLF notebooks);
3. the **JSON-escaped single-line form** — `json.Marshal(s)` yields `"-----BEGIN…\nAAAA…"`; the
   surrounding quotes are stripped so the literal two-character `\n` sequence matches inside a
   JSON or single-line log message;
4. every non-empty body line of the normalised text with length ≥ 4, skipping
   `-----BEGIN …-----` / `-----END …-----` marker lines and PEM header lines containing `:`
   (e.g. `Proc-Type: 4,ENCRYPTED`, `DEK-Info: AES-256-CBC,…`).

Keeping the BEGIN/END markers intact is deliberate: an operator must still recognise *that* a
key was logged (and which kind), while the base64 body — the actual secret material — is gone.
Body lines shorter than 4 bytes are skipped for the same reason as short secrets (R4).

## R4 — Why secrets shorter than 4 bytes are ignored

Replacing a 1–3 byte value (`"1"`, `"dev"`, `"yes"`) inside free-form log text destroys
readability and can corrupt unrelated tokens, while providing no real confidentiality: values
that short are not credentials. `len(s) < 4` and `strings.TrimSpace(s) == ""` are filtered
before de-duplication, so a whitespace-only or short secret cannot become a pattern at all.

## R5 — Where the secret set comes from

`ResolveForNodeResp` historically returned only `Values` and `MissingKeys`, so the worker knew
the *value* of a secret but not that it *was* one. Three options were considered:

a. Have the worker guess from key names (`*_TOKEN`, `*_KEY`). Rejected: heuristics enforce
   nothing (Constitution IV), and the config actor already knows the `IsSecret` flag.
b. Redact every `ResolvedEnv` value. Rejected: destroys legitimate operator-facing log text
   (`REGION=us-east-1`) and makes debugging blind.
c. Add an explicit `SecretKeys []string` to the response (**chosen**).

The `IsSecret` flag lives per-bucket (`Runs`, `Namespaces`, `Global`) as `storedItem{Value,
IsSecret, UpdatedAt}` with precedence `RunOverrides → Runs → Namespaces → Global`. The
requirement is *any-scope* secrecy: if `GITHUB_TOKEN` is secret globally and a non-secret
namespace entry overrides the value, the resolved value is still a credential. Therefore a
read-only helper `persistedStore.isSecretInAnyScope(ns, runID, key)` inspects the three buckets
**without touching `resolveOne`**, so value/missing-key behaviour stays byte-identical.

Keys that only exist in `RunOverrides` cannot be secret: `RunOverrides` carries no flag, and
per the frozen contract (slice 023) inline overrides are plain values.

## R6 — `ExecuteAction` error scrubbing must be a no-op when nothing is secret

Existing tests assert exact error strings (for example
`action action.git_push.publish env_refs["TOKEN"] ("MISSING") is not set or empty`). If the
daemon unconditionally replaced errors with a scrubbed copy, those assertions would still pass
(no secret in the text), but tests that compare error *identity* (`assert.ErrorIs`) would break.
The implementation therefore applies `redactError(err)` which returns the **original error
value** unless `Scrub(msg) != msg`. Only then is a new error built. This preserves every
existing observable behaviour while guaranteeing no plaintext escape.

`ExecuteActionResponse.Output` is a typed `cty` value transmitted as `ctyjson`; string
replacement inside the encoded JSON would silently change the declared type contract, so the
typed output is left untouched (explicit non-goal).

## R7 — Why scrubbing happens inside `Emit`, not at the publisher

`nodeLogPipeline.Emit` is the single funnel: it publishes to PubSub **and** marshals the same
`LogEvent` for the JSONL archive. Scrubbing there guarantees the two surfaces cannot diverge,
whereas scrubbing only in the publisher would still ship plaintext to `BlobStore` (and the
BlobStore object is the long-lived, downloadable artifact). The redactor is built once in
`runNodeTask` and injected via `logPipelineConfig.Redactor`, so the identical instance also
serves the outcome report — one secret set, one placeholder, no drift.

## R8 — Verified library facts

| Fact | Source |
| --- | --- |
| `strings.Replacer` prefers the earlier argument on a tie at one position | Go stdlib documentation for `strings.NewReplacer` |
| Git Basic auth encodes `x-access-token:<token>` | `internal/git/cli.go` |
| `git.AuthConfig` exposes `TokenRef`/`SSHKeyRef` only (no inline values) | `internal/git` types |
| `provider.Config` exposes `APIKey`/`APIKeyRef`/`BearerToken`/`BearerTokenRef` | `internal/provider/config.go` |
| `GatekeeperFailure` string fields: `Name`, `Command []string`, `DirtyFiles []string`, `Stdout`, `Stderr` | `internal/sandbox/runtime/spec.go` |
| `storedItem{Value, IsSecret, UpdatedAt}`; buckets `Runs`/`Namespaces`/`Global` | `internal/actor/config/actor.go` |
| Existing tool-handler layer uses uppercase `[REDACTED]` | `internal/action/runtime` (untouched) |

## Repair round 1 findings

**`ResultJSON` cannot be scrubbed textually.** Measured RED output: a four-digit secret used as a
JSON number produced `{"exit_code":[redacted],"note":"ok"}`, which is not valid JSON because the
placeholder is not quoted. Conversely a secret containing `"` or `\` is stored JSON-escaped
(`pa\"ss\\word-99`) so the plaintext pattern never matches. Decision: decode with
`json.Decoder` + `UseNumber`, scrub strings recursively, replace a non-string scalar whose literal
text matches with the placeholder **string**, and re-marshal only when the walk reports a change so
secret-free payloads stay byte-identical.

**Escaped CRLF keys need their own pattern.** `encoding/json` renders a CRLF key with literal
`\r\n`, while the LF-normalized key renders with `\n`; registering only the normalized escaped form
left `-----BEGIN …-----\\r\\n[redacted]…` behind. Decision: register `jsonEscapedSingleLine` for both
the normalized and the original text.

**Daemon-produced diagnostics are request-derived too.** The pinned `cty` JSON decoder reports
`unsupported attribute "<name>"`, echoing a value taken straight from the request, so the
`execute_action` `Config`/`Caller` decode branches must be scrubbed exactly like executor errors,
while `scrubError` keeps the original error when nothing matches.
