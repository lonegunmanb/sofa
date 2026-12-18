# Implementation Plan — Issue #105

## Approach

1. **QC-020 (`nib/worker/events.go`)**: Detect successful `sofa.worker.outcome` event payloads from the original event type before scrubbing the externally emitted type; structurally scrub string values with one-shot strict scrubbing (no streaming tail holdback) without rewriting object keys, preserving valid JSON schema/scalar types and exact finite string suffixes after `ResultJSON` structural sanitization in `emitWorkerOutcome`.
2. **QC-021 (`nib/redact/redactor.go`)**: Bound stream holdback by the full registered pattern length up to a fixed hard cap (`MaxStreamHoldbackBytes`); fail closed (hold all raw bytes) above the cap, and always use prefix-aware scan so long patterns split across writes are not emitted.
3. **QC-022 (`nib/redact/redactor.go`, `nib/worker/secrets/resolver.go`, `internal/worker/runner/worker_runner.go`, `internal/worker/runner/sofa_worker_executor.go`)**:
   - Include accepted 1–3 byte extra secrets when merging a redactor (`Merge`).
   - Strictly scrub diary fields via `ScrubStrict` and `scrubStrictSecretMessage`.
   - Strictly scrub JSON string values in `ResolvedSecrets.ScrubJSON`.
4. **QC-023 (`internal/worker/runner/plan_provider_rehydrate.go`)**: Return `""` immediately when a module-qualified provider address does not exist in the verified catalog.
5. **QC-024 (`internal/worker/runner/inline_secrets.go`, `sofa_worker_executor.go`, `sofa_merge_executor.go`, `nib/worker/events.go`)**: Make adapter `ScrubStrict` use strict scrubbing for non-strict base redaction values, and switch diagnostic/event payload fields to strict scrubbing.

## Old-Path Parity Table

| Old path / caller / field | New destination |
| --- | --- |
| `ScrubStrictStreamPrefix` fixed holdback fallback at `nib/redact/redactor.go` | Full-pattern prefix-aware `streamPrefixCut` with `MaxStreamHoldbackBytes` fail-closed cap |
| `ScrubStreamChunk` / `ScrubStreamPrefix` `min(MaxPatternLen-1, maxHoldback)` cap | Full-pattern holdback bounded by `MaxStreamHoldbackBytes` |
| `Redactor.Merge` `derivePatterns` (min 4 bytes) | `derivePatternsWithMinBytes(..., 1)` so merged inline short credentials are covered |
| `scrubDiaryInput` `r.Scrub(line)` | `r.ScrubStrict(line)` |
| `scrubDiary` -> `scrubStrings` (`secrets.Scrub`) | `scrubStrictStrings` (`scrubStrictSecretMessage`) |
| `ResolvedSecrets.ScrubJSON` string values / raw fallback `r.Scrub` | Strict scrubbing of string values and raw fallback; keys keep non-strict schema preservation |
| `resolveVerifiedProviderCanonical` qualified miss falls through | Fail closed (`return ""`) for module-qualified addresses |
| `inlineSecretAccess.ScrubStrict` / `proxyScrubbingSecrets.ScrubStrict` `base.Scrub` fallback | Strict base scrubbing derived from `SecretStrictScrubber` or `collectSecretValues` |
| `harnessEventPayloadFor` / `scrubSecretValue` / `scrubArtifactRefValues` non-strict `Scrub` | `scrubStrictSecretMessage` |
| `mergeDigestFor` / `emitMergeOutcome` non-strict scrub + byte-level marshal scrub | Strict structural field scrubbing before marshal |
| `attemptScopedControlPlane.PostBoardMessage` / `mirrorCheckpoint` snapshot key non-strict `Scrub` | `scrubStrictSecretMessage` in `sofa_worker_executor.go` |
| `scrubbingEventSink.Emit` event type `Scrub` and unconditional key scrub | `ScrubStrict(event.Type)`; original type retained for successful `sofa.worker.outcome` classification; finite successful outcome strings use one-shot `ScrubStrict` and preserve schema keys/suffixes |

## Verification

Targeted regression tests in `nib/redact`, `nib/worker`, `nib/worker/secrets`, and `internal/worker/runner`, then race tests, `golangci-lint`, and `nibboundary`.
