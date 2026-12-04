# Contract: `internal/redact`

**Feature Directory**: `specs/068-streaming-and-persisted-log-secret-redaction/`

## Package

`github.com/lonegunmanb/sofa/internal/redact`

Imports allowed: **standard library only** (`encoding/base64`, `encoding/json`, `net/url`,
`sort`/`slices`, `strings`). No `internal/...` import, no I/O, no clock, no randomness, no
goroutines.

## Exported surface (frozen)

```go
const Placeholder = "[redacted]"

type Redactor struct{ /* unexported fields only */ }

func New(secrets []string) *Redactor
func (r *Redactor) Scrub(s string) string
```

No other exported identifier may exist in the package.

## `New`

| Precondition | Behaviour |
| --- | --- |
| `nil`, `[]string{}` | returns a usable `*Redactor` whose `Scrub` is an exact pass-through |
| a secret with `strings.TrimSpace(s) == ""` | ignored |
| a secret with `len(s) < 4` | ignored |
| duplicate secrets / duplicate derived forms | registered once |
| a derived form equal to `Placeholder` | never registered |

Pattern ordering contract: **byte length strictly descending, ties lexicographic ascending**.
`strings.NewReplacer` prefers earlier arguments when several patterns match at the same
position, so this ordering makes the longest key win and makes suffix leakage impossible.

## `Scrub`

| Case | Result |
| --- | --- |
| `r == nil` | `s` unchanged |
| no usable pattern registered | `s` unchanged |
| one or more matches | every non-overlapping match replaced with exactly `Placeholder` |
| matches at the same offset | the longest (earliest) pattern wins |
| `s` empty | `""` |

Utf-8 safety: patterns and input are byte strings; replacement of a pattern never splits a
valid multi-byte character because the derived forms are whole byte sequences.

## Test contract (Tier 1)

1. Overlapping `sk-abc` + `sk-abcdef1234`: full key replaced once, output contains no
   `def1234` suffix.
2. Prefix-only text (`"token=sk-abc"`) is replaced.
3. Short secrets (`"yes"`, `"1"`, `"dev"`) leave text untouched.
4. `New(nil)` / `New([]string{})` and a nil receiver pass through.
5. Git Basic Base64 forms are replaced.
6. URL-encoded form is replaced.
7. Multi-line OpenSSH key: whole text, CRLF form, JSON-escaped `\n` form and each base64 body
   line become `[redacted]`, while `-----BEGIN …-----` / `-----END …-----` markers remain.
8. The placeholder is exactly `[redacted]`.
9. A JSON-escaped CRLF private key collapses to one placeholder; a JSON-escaped LF key keeps its
   existing behaviour.

## Structured-payload helper (daemon-side, not exported by `internal/redact`)

`Scrub` is a pure textual replacement, so calling it on a serialized JSON document is unsafe in two
ways: a numeric token equal to a secret would be replaced by the bare placeholder (invalid JSON),
and a secret containing a quote or backslash only ever appears in its JSON-escaped form.

`internal/worker/daemon` therefore scrubs structured payloads through `scrubResultJSON`, which:

- decodes with `json.Decoder` + `UseNumber` (numbers keep their literal text);
- scrubs every string value recursively;
- replaces a non-string scalar whose literal text equals a secret with the placeholder as a JSON
  **string**, so the document stays valid;
- re-marshals only when something actually changed, so a secret-free payload serializes
  byte-identically;
- falls back to the textual `Scrub` when the payload is not decodable JSON.
