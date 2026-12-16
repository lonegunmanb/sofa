# Slice 208 Summary — SecretRefs In-Memory Resolution and 8 KiB Sliding-Window Redaction

## Implementation

- `nib/model/task.go`: added the closed `SecretScope*` constants, strict
  `SecretRef.UnmarshalJSON` (`DisallowUnknownFields` plus trailing-document
  check), and `SecretRef.Validate` for logical names, uppercase host-key
  sources, closed scopes, and inline plaintext rejection without echoing the
  rejected value. `TaskSpec.Validate` validates every `SecretRef`.
- `nib/worker/secrets/resolver.go`: added `SecretResolver`,
  `Authorizer`/`NamespacePolicy` (allowed namespaces, normalized namespace
  source prefix, shared sources, closed scopes), `HostResolver` (injected or
  default `os.LookupEnv`), secret-free structured `*ResolveError` codes, and
  `ResolvedSecrets` with scope-gated `ValuesForScope` (`redact_only` never
  exposed), `Scrub`, `ScrubJSON`, `ScrubStreamChunk` using the 8 KiB
  (`8192`-byte) sliding window, `ScrubStreamPrefix`, stateful
  `StreamScrubber` using prefix-aware holdback, and `Clear`.
- `nib/redact/redactor.go`: preserved the fixed 8 KiB `ScrubStreamChunk`
  contract and added `ScrubStreamPrefix`, backed by a first-byte pattern index
  and UTF-8-safe prefix cut, so unrelated text is emitted immediately while
  only trailing bytes that could complete a registered secret pattern are
  retained across writes.
- `nib/worker/executor/spi.go`: added `SecretAccess` and optional
  `SecretRuntime` for trusted in-process host components; the plugin-facing
  `Runtime` surface does not expose raw secret values.
- `nib/worker`: `Options` accepts `SecretResolver` (defaults to
  `HostResolver`) and `EventSink`. Task admission resolves refs in memory
  outside the worker mutex, re-checks capacity/duplicate/fencing, and clears
  resolved values on rejection; `AssignedTask` and sandbox capabilities retain
  logical refs only. `taskRuntime` owns one task-scoped
  `*scrubbingEventSink`; `Runtime.Events()` returns that same stateful sink on
  every call. The sink keeps a persistent `StreamScrubber` per logical stream
  (`event type + payload field path`), scrubs JSON strings/arrays/maps and
  re-encodes valid JSON, handles non-JSON payload fragments through a raw text
  stream, statelessly scrubs event types and JSON keys, and zeroes held tails
  on task exit. `runTask` exposes the task secret capability through
  `SecretRuntime`, scrubs checkpoint metadata/data before blob persistence and
  TaskActor calls, outcome digests/artifact refs, and failed-error digest
  input, then clears event stream state before clearing resolved references.
- `nib/server`: `POST /api/v1/tasks` validates `TaskSpec.SecretRefs` before
  calling the TaskActor (`422 INVALID_SECRET_REF`; unknown inline JSON fields
  remain `400 INVALID_INPUT`). `GET /api/v1/tasks/{task_id}` validates stored
  refs and returns `502 TASK_STATE_INVALID` instead of echoing corrupted
  plaintext. WS task events remain limited to IDs/generation/status.
- `tests/arch/testdata/nib_dependency_snapshot.json`: updated for the new
  `nib/worker/secrets` package, which imports only `nib/model` and
  `nib/redact`.

## Tests and Verification

- Added/updated `nib/model/task_test.go`,
  `nib/worker/secrets/resolver_test.go`,
  `nib/worker/secrets_integration_test.go`, and
  `nib/server/tasks_test.go` covering cross-8-KiB secret streams,
  `OwnerRef`/`Scope` authorization rejection, structured errors, scope gating,
  `redact_only`, JSON scrubbing, admission rejection before executor calls,
  event/checkpoint/outcome scrubbing, `AssignedTask`/environment/sandbox
  zero-leak, post-task clearing, REST/WS zero-leak, and corrupted-state
  protection.
- Added `nib/redact/redactor_test.go` prefix-aware stream tests covering
  immediate emission of unrelated text, partial-secret tail retention,
  prefix-overlapping patterns, exact 8 KiB boundary splits, arbitrary chunk
  sizes, and bounded binary-noise progress.
- Added worker regression tests
  `TestWorkerScrubsSecretSplitAcrossConsecutiveEvents` and
  `TestWorkerScrubs8KiBSecretSplitAcrossConsecutiveEvents`. They split one
  resolved secret across the payload boundary of two consecutive `Emit` calls
  (re-requesting `Runtime.Events()` each time), assert both payloads remain
  valid JSON, and assert no emitted payload or reconstructed stream contains
  either half of the secret; the 8 KiB test also preserves surrounding text.
- `go test ./nib/worker/... ./nib/redact/...` — passed.
- `golangci-lint run ./nib/worker/... ./nib/server/... ./nib/model/...` —
  `0 issues`.
- `go run ./cmd/nibboundary ./nib/...` — passed.
- `go run ./scripts/check-go-quality.go` — passed (`gofmt`, `go vet ./...`,
  nibboundary, `golangci-lint` with `funlen <= 80` and `gocognit <= 30` on
  root and plugin modules, and full `go test ./... -count=1 -p 1` including
  `tests/arch`).
- Forbidden parallel-sibling paths (`nib/actor/registry/**`, `nib/sched/**`,
  `nib/daprhost/**`, `nib/artifact/**`) were not modified.
- No new KMS, no test backdoors, and no `sofa/internal`, HCL, or `cty`
  dependencies were introduced in `nib/`.

## QC-001 Rework — Cross-Event Stream Redaction

- **Root cause**: the original `scrubbingEventSink.Emit` called
  `ResolvedSecrets.ScrubJSON` independently for each event payload. If a
  secret was split across two consecutive payloads, neither payload contained
  the complete secret and the partial secret prefix was emitted verbatim.
- **Fix**: the event sink now owns task-scoped persistent `StreamScrubber`s
  keyed by event type and JSON field path. JSON strings are stream-scrubbed
  before re-encoding, raw payloads share a raw text stream, and the sink is
  returned unchanged by `Runtime.Events()` for the whole task lifetime. Task
  exit finalizes streams (refined by QC-002 below) before secret memory is
  cleared.
- **Regression protection**: `TestWorkerScrubsSecretSplitAcrossConsecutiveEvents`
  and `TestWorkerScrubs8KiBSecretSplitAcrossConsecutiveEvents` fail against
  the old stateless scrubber and pass with the stateful sink; the prefix-aware
  redactor tests cover arbitrary chunk boundaries.
- **Verification**: `go run ./cmd/nibboundary ./nib/...` passed and
  `go run ./scripts/check-go-quality.go` passed end-to-end (gofmt, `go vet
  ./...`, nibboundary, `golangci-lint` with `funlen <= 80`/`gocognit <= 30`
  reporting `0 issues` for root and both plugin modules, and full `go test
  ./... -count=1 -p 1`, including `nib/redact`, `nib/worker`,
  `nib/worker/secrets`, `nib/server`, and `tests/arch`).

## QC-002 Rework — Final Event Tail Preservation

- **Root cause**: `scrubbingEventSink.Clear` discarded every `StreamScrubber`
  pending tail via `StreamScrubber.Clear` without flushing it. A final
  non-secret suffix that happened to be a proper prefix of a registered secret
  pattern was therefore dropped at task cleanup.
- **Fix**: replaced discard-only `Clear` with stream-aware
  `scrubbingEventSink.Finalize(ctx)`. Each stream records its event type,
  payload shape (JSON value, top-level JSON string, or raw fragment), and
  structured JSON path. On finalization the sink calls
  `StreamScrubber.Flush` (which scrubs the tail with `ResolvedSecrets.Scrub`),
  zeroes each scrubber, rebuilds a valid payload at the original event type
  and path, clears the stream map, marks the sink closed, and emits the
  non-empty scrubbed tails. `taskRuntime.finalizeEvents` runs after
  `TaskExecutor.Execute` returns and before task settlement (with a panic-safe
  defer), so full stream text is delivered before completion and late events
  are dropped.
- **Regression protection**:
  `TestWorkerPreservesNonSecretEventTailMatchingSecretPrefix` covers JSON
  object, top-level JSON string, and raw fragment payloads ending in a
  non-secret suffix that is a prefix of a registered secret and asserts the
  complete text survives task completion.
  `TestWorkerFinalTailRedactsSecretHeldByLongerPrefix` proves a held tail that
  is itself a complete shorter secret overlapping a longer pattern is scrubbed
  to `[redacted]` on flush rather than emitted raw.
  `TestScrubbingEventSinkFinalizeClearsStateAndRejectsLateEvents` asserts the
  stream map is cleared, the sink is closed, finalization is idempotent, and
  late events are not forwarded.
- **Verification**: `go test ./nib/worker/... ./nib/redact/... -count=1`,
  `go vet ./nib/worker/...`, `go run ./cmd/nibboundary ./nib/...`, and
  `golangci-lint run ./nib/worker/...` (`0 issues`) passed; the authoritative
  `go run ./scripts/check-go-quality.go` run exited 0 with all Go test
  packages passing, including `nib/worker`, `nib/worker/secrets`,
  `nib/redact`, `tests/arch`, and the full root/plugin lint gates.
