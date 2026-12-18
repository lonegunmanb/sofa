# Issue #105 — Harden deferred Issue #102 redaction & provider-lookup edge cases

## Summary

Close five deferred edge cases (`QC-020`..`QC-024`) left after Issue #102 without changing public contracts:

- **QC-020** — Preserve successful outcome `ResultJSON` schema/scalars at the final event sink under short-value strict redaction, including secrets that collide with JSON syntax tokens.
- **QC-021** — Cover registered stream secrets longer than `StreamWindowBytes` in strict streaming redaction without leaking straddling fragments.
- **QC-022** — Strictly scrub short inline credentials from checkpoint diary text fields and checkpoint JSON payloads.
- **QC-023** — Fail closed when a module-qualified provider reference is absent from the verified plan catalog instead of falling back to another provider's credentials.
- **QC-024** — Avoid non-strict `Scrub` fallbacks through adapter bases for diagnostic/event payload scrubbing.

## Scope

Only `internal/worker/runner/**`, `nib/redact/**`, `nib/worker/**`, and `specs/fix-issue105-issue102-edge-cases/**`.

## Acceptance Criteria

1. `nib/worker` final event sink classifies successful `sofa.worker.outcome` payloads using the original event type before scrubbing the externally emitted type, preserves `result_json` object keys, nested objects, arrays, numbers, booleans, and nulls, redacts short secrets in string values, and emits finite outcome strings completely without losing suffixes held by streaming holdback.
2. Oversized registered secrets (> `StreamWindowBytes`) are never leaked across stream chunk boundaries in strict and non-strict streaming.
3. Minimal 1–3 byte inline credentials are absent from checkpoint diary fields persisted or mirrored by runners.
4. A missing module-qualified provider lookup returns no selection and registers no substitute provider credentials.
5. Adapter wrappers implementing `SecretStrictScrubber` strictly scrub values from non-strict bases, and diagnostic/event payloads never use non-strict scrubbing for accepted short secrets.
6. Regression tests cover all five cases plus compatibility/non-regression behavior.
