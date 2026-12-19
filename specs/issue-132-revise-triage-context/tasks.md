# Issue #132 Tasks

- [x] T001 Extend `ReviseTriagePromptInput` with `WorkerSummary`, `GitDiffSummary`, `PriorHumanDecisions` and byte-cap constants (12/24/8 KiB) in `internal/worker/runner/revise_triage.go`.
- [x] T002 Render non-empty optional context through `writeUntrustedFence` and omit empty fences in `BuildReviseTriagePrompt`.
- [x] T003 Add untrusted-claim instruction for `<untrusted_worker_summary>` and sharpen the `keep_blocker` / `downgrade_to_nit` rubric.
- [x] T004 Retain latest non-empty worker completion summary in `runState.lastWorkSummary` via `absorbWorkResult`.
- [x] T005 Implement host collection helpers for scrubbed worker summary + `summary.md`, fail-open base-to-head `git diff --stat` and issue-path targeted hunks, and prior human decisions/directives/plans.
- [x] T006 Wire scrubbed `WorkerSummary`, `GitDiffSummary`, and `PriorHumanDecisions` into `runReviseTriageGate` before `ReviseTriageCompleter.Complete`.
- [x] T007 Add prompt tests for fence rendering, sharpened rubric, empty-field omission, injection escaping, and byte caps (`revise_triage_test.go`).
- [x] T008 Add phase tests for end-to-end context forwarding, secret redaction, real temp-repo git diff stat + targeted hunks, fail-open on git/head error, and worker summary retention (`revise_triage_phase_test.go`).
- [x] T009 Run targeted tests, `go test -race -count=1 ./internal/worker/runner/...`, and `golangci-lint run ./internal/worker/runner/...` all green.
- [x] T010 Write `/.sofa/artifacts/summary.md` with `## Production Wiring` and `## Rerun & Compat Tests`.
- [x] T011 Stabilize the pre-existing `TestSEP3415Webhook_HTTPStatusRetryMatrix` HTTP 429 timing race and pass `go run ./scripts/check-go-quality.go`.
