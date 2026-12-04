# Feature Specification: Known-Secret Redaction for Streaming Logs, Persisted JSONL and Failure Reports

**Feature Directory**: `specs/068-streaming-and-persisted-log-secret-redaction/`

**Created**: 2026-12-04

**Status**: Implemented by this slice

**Blueprint**: `docs/stage6/068-streaming-and-persisted-log-secret-redaction.md` (verbatim authority)

## Goal

Guarantee that a value the control plane has already classified as **secret** can never reach
an operator-visible surface in plaintext, even when a harness, gatekeeper, Git adapter or
action executor echoes it back:

1. **Streaming events** — every `LogEvent` published to PubSub.
2. **Persisted JSONL** — the per-`(run, node, epoch)` log archive uploaded to `BlobStore`.
3. **Failure reports** — `NodeOutcomeReport`, `MergeOutcomeReport` (including
   `GatekeeperFailure` text) and `execute_action` error/response strings.

The redaction is a **known-secret allow-list scrub**, not a heuristic detector: only values the
control plane already tags `IsSecret` (or that the daemon can prove are credentials) are
replaced. It must work with **zero external dependencies** and never require an LLM to police
it (Constitution IV).

## Non-Goals

- **No entropy/regex secret *detection*.** Unknown secrets are out of scope; only known values
  and their derived encodings are scrubbed.
- **No change to `internal/action/runtime`.** The tool handler there already emits `[REDACTED]`
  for its own surfaces; this slice adds the daemon-side layer only.
- **No change to `internal/actor/run/run_actor.go`, `internal/sandbox/spec`,
  `internal/planner` or `docs/hcl-contract.md`.** A parallel slice owns those files.
- **No typed-output rewriting.** `ExecuteActionResponse.Output` is a typed `cty` value and is
  left byte-identical; only the scalar `UpdatedURL/UpdatedBranch/UpdatedSHA` fields are
  scrubbed.
- **No new HCL surface.** No block, attribute or meta-argument is added; `golden` decoding is
  untouched (Constitution V / AGENTS.md §5).
- **No `go.mod` change.** `internal/redact` is standard-library only.

## Frozen Invariants

1. **Placeholder is exactly `[redacted]`** (lowercase) for this new layer. The pre-existing
   tool-handler placeholder `[REDACTED]` is **never** altered by this slice, and the existing
   `TestWorkerDaemon_ExecuteActionToolErrorRedactsEnv` assertion keeps passing verbatim.
2. **Longest match first.** Patterns are applied in strictly descending byte length, so a full
   key always wins over one of its own prefixes and no suffix of a key can leak.
3. **Nil-safety.** A `nil` `*Redactor` and a redactor built from zero usable secrets are both
   exact pass-throughs.
4. **Short values are never secrets.** Values shorter than 4 bytes (or blank after trimming)
   are ignored, because replacing a 1–3 byte value would corrupt unrelated log text.
5. **Scrubbing is before the boundary.** PubSub publish, `json.Marshal` for JSONL and the
   `BlobStore` upload all observe scrubbed text — never the reverse order.
6. **Errors stay byte-identical when nothing is secret.** Scrubbing an error message must only
   replace it when the redactor actually changed it, so all existing exact-error assertions
   keep passing.
7. **Determinism.** The same secret set always produces the same pattern order and therefore
   the same output; no map iteration order leaks into the result.

## User / Operator Stories

### Story 1 (P0) — A secret echoed by a harness never lands in the log archive

*As an operator*, when a harness or tool prints a resolved secret, neither the live PubSub
event stream nor the archived `.jsonl` contains the plaintext.

**Acceptance**

- A `LogEvent` whose `Text` (and `ErrorMessage`) contains a `ResolvedEnv` secret for a key
  listed in `StartNodeRequest.SecretKeys` is published and persisted with `[redacted]` in
  place of the secret.
- The same event carrying the Git Basic `Authorization` Base64 form
  (`base64("x-access-token:<token>")`, `base64("oauth2:<token>")`, `base64(":<token>")`,
  `base64("<token>:")`) is also scrubbed, because `internal/git/cli.go` uses those encodings.
- A model-provider inline `api_key`/`bearer_token` echoed in the same event is scrubbed.
- A non-secret `ResolvedEnv` value in the same event survives verbatim.

### Story 2 (P0) — Failure reports never carry the plaintext

*As an operator*, a failed node, a failed merge and a gatekeeper rejection all reach the
dashboard redacted.

**Acceptance**

- `NodeOutcomeReport.Outcome.FailureReason`, `.FallbackReason`, `.PauseReason`,
  `.ResultJSON` and `NodeOutcomeReport.ErrMessage` are scrubbed before delivery.
- `MergeOutcomeReport.Result.FailureReport`, `.ErrMessage`, and every string field of
  `.Result.GatekeeperFailure` (`Name`, each `Command`, `DirtyFiles`, `Stdout`, `Stderr`) are
  scrubbed before delivery.
- Executor errors that embed request data (for example
  `errors.New("push failed: <secret>)`) are scrubbed on the `execute_action` return path.

### Story 3 (P0) — The control plane tells the worker which keys are secret

*As the platform*, `ConfigActor.ResolveForNode` reports which resolved keys are secret without
changing value/missing-key semantics.

**Acceptance**

- A key is listed in `ResolveForNodeResp.SecretKeys` iff it resolved to a value **and** is
  marked `IsSecret` in **any** of the Run, normalized Namespace or Global buckets — including
  when a `RunOverrides` value won, and including when a higher-precedence scope stored the same
  key as non-secret.
- Keys present only in `RunOverrides`, and keys that did not resolve, are **not** listed.
- `Values` and `MissingKeys` are byte-identical to the pre-068 behaviour.
- `SecretKeys` is ascending and de-duplicated (duplicate requested keys yield one entry).

### Story 4 (P0) — Every dispatch carries the secret key set

*As the platform*, the secret key set travels from the config actor to each execution surface.

**Acceptance**

- `StartNodeRequest.SecretKeys` and `RunMergeCandidateRequest.SecretKeys` mirror
  `ResolveForNodeResp.SecretKeys` and stay `nil` when no resolver call happened.
- `ExecuteActionRequest.SecretKeys` covers all `EnvRefs` values **and** names (action env refs
  are credential values resolved locally) plus every non-empty `SourceCredentials[*].TokenRef`
  and `SSHKeyRef`; the list is sorted and de-duplicated.

### Story 5 (P1) — Derived encodings and multi-line keys are covered

*As a security reviewer*, a PEM/OpenSSH private key logged whole, CRLF-terminated, JSON-escaped
or line-by-line is fully redacted while its `-----BEGIN/END-----` markers remain readable.

**Acceptance**

- The original text, its `\r\n`-normalised form and its JSON-escaped single-line form
  (literal `\n` sequences) are replaced with `[redacted]`.
- Each non-empty body line of length ≥ 4 is replaced; `-----BEGIN …-----` / `-----END …-----`
  lines and PEM headers containing `:` (e.g. `Proc-Type:`) are preserved.
- URL-escaped (`url.QueryEscape`) and path-escaped (`url.PathEscape`) forms of a single-line
  secret are replaced as well.

## Functional Requirements

- **FR-1** `internal/redact` exposes exactly `Placeholder = "[redacted]"`,
  `type Redactor`, `func New(secrets []string) *Redactor` and
  `func (r *Redactor) Scrub(s string) string`, with standard-library imports only.
- **FR-2** `New` ignores blank (`strings.TrimSpace(s) == ""`) and short (`len(s) < 4`) secrets,
  de-duplicates patterns and sorts them strictly descending by byte length with lexicographic
  tie-break before building a single `strings.Replacer`.
- **FR-3** For each valid single-line secret, `New` adds the Git Basic Base64 forms of
  `x-access-token:<s>`, `oauth2:<s>`, `:<s>` and `<s>:`, plus `url.QueryEscape(s)` and
  `url.PathEscape(s)` when they differ from `s`.
- **FR-4** For a multi-line secret, `New` adds the original text, the `\r\n`-normalised text,
  the JSON-escaped single-line form (marshalled then stripped of surrounding quotes) and every
  non-empty body line of length ≥ 4, skipping PEM `BEGIN`/`END` markers and PEM header lines
  containing `:`.
- **FR-5** `Scrub` replaces every match with exactly `[redacted]`; a nil receiver, `New(nil)`
  and `New([]string{})` return the input unchanged; no pattern equal to the placeholder is
  ever registered.
- **FR-6** `ResolveForNodeResp` gains `SecretKeys []string` (`json:"secret_keys,omitempty"`)
  with the any-scope `IsSecret` semantics of Story 3, leaving `resolveOne` precedence intact.
- **FR-7** `daemon.StartNodeRequest`, `daemon.RunMergeCandidateRequest` and
  `daemon.ExecuteActionRequest` gain `SecretKeys []string` (`json:"secret_keys,omitempty"`),
  populated by the node actor, merge actor and `buildAfterStepRequest` respectively.
- **FR-8** `WorkerDaemon` builds one redactor per request from `SecretKeys`, `ResolvedEnv`,
  `git.AuthConfig` token/SSH refs and model-provider inline/`*Ref` credentials, treating nil
  maps and nil pointers as absent.
- **FR-9** `nodeLogPipeline.Emit` scrubs `LogEvent.Text` and `LogEvent.Error` **before**
  `PubSub.PublishEvent` and **before** `json.Marshal`, so streaming and every persisted copy
  agree.
- **FR-10** `runNodeTask` scrubs the node outcome/report strings, `runMergeTask` scrubs the
  merge outcome/report strings (including `GatekeeperFailure`), and `ExecuteAction` scrubs the
  returned error and `UpdatedURL/UpdatedBranch/UpdatedSHA` while leaving the typed `Output`
  untouched.
- **FR-11** Scrubbing a returned error preserves the original text whenever the redactor
  changed nothing.
- **FR-12** No existing test assertion is weakened, in particular
  `TestWorkerDaemon_ExecuteActionToolErrorRedactsEnv`.
- **FR-13** Scrubbing a structured JSON payload (`ResultJSON`) MUST leave the document valid:
  string values are redacted recursively, a non-string scalar equal to a secret becomes the
  placeholder **string**, and a payload that contains no secret MUST serialize byte-identically.
- **FR-14** Request-derived diagnostics that the daemon itself produces — including `cty` decode
  errors for `ExecuteAction` `Config`/`Caller` wire values — MUST be scrubbed with the same
  redactor the request built, while keeping the exact text when nothing matches.

## Success Criteria

- Every acceptance scenario above is covered by a Tier 1 `go test` case.
- `gofmt -l .` is empty, `go vet ./...` passes, the targeted packages and the full suite
  (`go test ./... -count=1`) pass.
- No file outside the declared write set changes.
