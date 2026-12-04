# Requirements Checklist: Known-Secret Redaction

**Feature Directory**: `specs/068-streaming-and-persisted-log-secret-redaction/`

## Specification quality

- [x] Goal names the three leak surfaces (streaming PubSub, persisted JSONL/BlobStore, failure
      reports) and the allow-list (known-secret) nature of the scrub.
- [x] Non-goals exclude secret *detection*, `internal/action/runtime`, `run_actor.go`,
      `internal/sandbox/spec`, `internal/planner`, `docs/hcl-contract.md`, `specs/060-*`, typed
      output rewriting and any `go.mod` change.
- [x] Frozen invariants state the exact placeholder, the longest-match-first rule, nil-safety,
      the short-secret floor, the scrub-before-boundary ordering, byte-identical errors and
      determinism.
- [x] Every acceptance scenario names a concrete assertion (overlapping `sk-abc` /
      `sk-abcdef1234`, four Git Basic Base64 shapes, CRLF/JSON-escaped PEM forms, any-scope
      `IsSecret`, `RunOverrides`-only exclusion, ascending de-duplicated order).
- [x] Prioritised user stories (P0 ×4, P1 ×1) each have independent acceptance criteria.
- [x] Edge cases covered: nil/empty secret sets, blank secrets, `len < 4`, multi-line keys,
      PEM headers, duplicate requested keys, missing keys, nil map/pointer inputs.

## Constitution alignment

- [x] **I. Spec-First**: `spec.md`, `research.md`, `data-model.md`, `contracts/`, `quickstart.md`,
      `checklists/requirements.md`, `plan.md` and `tasks.md` exist before any production Go file.
- [x] **II. TDD**: `tasks.md` lists failing test tasks (with recorded verbatim RED output)
      before every implementation task; each is ticked only after green.
- [x] **III. Pure core**: `internal/redact` is standard library only, no `internal/...` imports,
      no I/O; all new tests are Tier 1.
- [x] **IV. Runtime enforcement**: redaction is code (a `strings.Replacer` over known secrets),
      never a prompt instruction.
- [x] **V. Parity**: the daemon scrubs identically in standalone and distributed modes because
      the redactor is built from the request payload, not from process state.
- [x] **VI. Surgical sizing**: one new package, one request field family, one scrubbing layer.
      No `golden` capability is re-implemented; no HCL surface changes.
- [x] **No Git mutation**: no `git add/commit/push/checkout/reset/clean` was run.
- [x] **Write boundaries**: only the declared write-set files were written.

## Security review

- [x] A secret cannot reach PubSub unscrubbed (scrub precedes publish).
- [x] A secret cannot reach the `.jsonl` file or `BlobStore` unscrubbed (scrub precedes
      `json.Marshal`).
- [x] Derived encodings (Git Basic Base64 ×4, URL-escaped ×2) are covered, so encoding the
      secret does not bypass redaction.
- [x] Multi-line PEM/SSH keys are covered whole, CRLF-normalised, JSON-escaped and line-by-line.
- [x] `GatekeeperFailure` command/dirty-file/stdout/stderr text is covered because gatekeeper
      output routinely echoes repository content.
- [x] The typed action output is deliberately not rewritten, avoiding silent contract drift.
