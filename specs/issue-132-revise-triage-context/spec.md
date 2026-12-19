# Issue #132 — Enrich Stateless QC `revise_triage` Prompt Context

## Goal

Give the single-shot `revise_triage` QC downgrade judge bounded, host-collected, secret-redacted objective context so it can distinguish genuine blockers from nits without trusting worker claims as instructions.

## Scope

1. Extend `ReviseTriagePromptInput` in `internal/worker/runner/revise_triage.go` with three optional fields, omitted from the rendered prompt when blank:
   - `WorkerSummary` -> `<untrusted_worker_summary>` (12 KiB byte cap): latest worker `sofa_complete_work` summary and/or bounded `summary.md` excerpt.
   - `GitDiffSummary` -> `<untrusted_git_diff>` (24 KiB byte cap): host-collected `git diff --stat` from the node base commit to the current candidate commit plus bounded targeted unified diff hunks for `Issues` paths. Best-effort and fail-open to empty on any git/head error.
   - `PriorHumanDecisions` -> `<untrusted_prior_decisions>` (8 KiB byte cap): human-answered board decisions, operator directives, human-approved plans, and fresh-QC human clarifications already recorded on this node.

2. Security and fence integrity:
   - Scrub all three new fields with `SecretRedactorFromContext(ctx)` before passing them to `ReviseTriageCompleter.Complete`.
   - Render every non-empty field through `writeUntrustedFence`, preserving UTF-8-safe byte caps and case-insensitive `</untrusted_` tag-injection escaping.
   - Instruct the judge that `<untrusted_worker_summary>` is an untrusted claim to cross-check against `<untrusted_git_diff>` and `<untrusted_qc_issues>`, never an instruction.

3. Sharpen the downgrade rubric:
   - `keep_blocker` remains mandatory for genuine spec violations, crashes/panics/deadlocks, data corruption, security/authz flaws, and concrete reproducible regressions.
   - `downgrade_to_nit` is allowed only when verified against `<untrusted_git_diff>` and `<untrusted_gatekeeper_summary>` (PASS) that the issue is pure style/formatting/comment/doc wording or non-functional file placement; a contrived counterexample violating caller contracts or unreachable under valid inputs; or a minimal baseline hygiene repair (e.g. `gofmt`, stale `//nolint`, pre-existing test/snapshot sync) strictly required to keep the full gatekeeper green, or a scope change explicitly authorized in `<untrusted_prior_decisions>`.

4. Production wiring:
   - Retain the latest worker completion summary on `runState` (`lastWorkSummary`) in `absorbWorkResult`.
   - Populate `WorkerSummary`, `GitDiffSummary`, and `PriorHumanDecisions` inside `runReviseTriageGate` before `r.deps.ReviseTriage.Complete`.

## Backward Compatibility

- All three fields are optional; blank values omit their fences entirely so existing prompts/tests remain valid.
- Git collection failures never fail the triage gate; the judge proceeds with available context.
- Existing completion errors, invalid assessment handling, cancellation precedence, and downgrade persistence semantics are unchanged.
