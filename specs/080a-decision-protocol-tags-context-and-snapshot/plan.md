# Implementation Plan: Decision Protocol Categories, Tags, Required Context, Widget Offload & Snapshot

**Feature**: `specs/080a-decision-protocol-tags-context-and-snapshot`
**Branch**: `080a-decision-protocol-tags-context-and-snapshot`
**Blueprint**: `docs/stage6/080a-decision-protocol-tags-context-and-snapshot.md`

## Technical Context

- **Language/Runtime**: Go (`module github.com/lonegunmanb/sofa`), Dapr Actor SDK, `hashicorp/go-plugin`
  harness boundary. No new dependencies.
- **Packages touched**:
  - `internal/session` — protocol types, quotas, normalization/validation, deep scrubbing, tool schema,
    handler entry validation.
  - `internal/worker/daemon` — one-line delegation of `scrubDecisionRequest` to
    `DecisionRequest.Scrub`.
  - `internal/actor/node` — `DecisionCard`/`DecisionAnswer`/`DecisionContextSnapshot`, pre-lock
    widget blob offload, snapshot builder, trap category, structured answer validation, fenced
    interjection, deep card cloning.
- **Storage**: existing `blob.Store` boundary; the real signature is
  `Put(ctx context.Context, key string, r io.Reader, expectedSHA256 string) (ObjectMeta, error)`.
- **Testing**: Tier 1 pure unit tests (`go test ./...`). No integration-tag changes required beyond a
  fixture `context` key.

## Constitution Check

| Principle | Verdict | Evidence |
| --- | --- | --- |
| I. Spec-First | PASS | `spec.md`, this plan, `research.md`, `data-model.md`, `contracts/`, `tasks.md` authored before production code. |
| II. Strict TDD | PASS | Every test task precedes its implementation task; RED reasons recorded in `tasks.md`. |
| III. Pure Core & Boundaries | PASS | Snapshot builder is pure over `persistedNodeState`; blob offload goes through the existing `blob.Store` interface; no container/Dapr coupling added. |
| IV. Runtime Enforcement Over Prompt Trust | PASS | Quotas, category forgery rejection, answer validation, and required context are enforced in Go, not prompts. |
| V. Single-Node & Distributed Parity | PASS | All changes live in the shared node actor/session code used by both modes. |
| VI. Research-First & Surgical Sizing | PASS | Upstream/stale-signature investigation recorded in `research.md`; scope limited to five production files. |

## File Allowlist

Production:

- `internal/session/diary.go`
- `internal/session/protocol_tools.go`
- `internal/worker/daemon/daemon.go` (`scrubDecisionRequest` body only)
- `internal/actor/node/types.go`
- `internal/actor/node/actor.go` (decision-card/outcome/submit/clone/snapshot regions only)

Tests and fixtures:

- `internal/session/gates_test.go` (new)
- `internal/session/board_conversation_test.go` (fixture `context` only)
- `internal/worker/daemon/daemon_test.go`
- `internal/worker/runner/runner_test.go` (fixture `context` only)
- `internal/actor/node/node_test.go`

Spec artifacts: `specs/080a-decision-protocol-tags-context-and-snapshot/**`.

Forbidden: `internal/tool/**` decision code, `internal/actor/run/**`, `internal/server/**`,
`web/**`, `internal/actor/registry/**`, `internal/diverge/**`.

## Complexity Tracking

| Deviation | Blueprint/Prompt statement | Actual codebase | Resolution |
| --- | --- | --- | --- |
| Patch location | Brief mentions `internal/tool/` and `internal/actor/run/` | `sofa_request_decision` lives in `internal/session/protocol_tools.go` + `diary.go`; node persistence in `internal/actor/node/` | Implemented in the real locations; no files created under `internal/tool/`. |
| Blob `Put` arity | Blueprint §3.2.1 calls `Put(ctx, key, reader, int64(size), sha)` (5 args) | `blob.Store.Put(ctx, key, io.Reader, expectedSHA256)` (4 args, returns `ObjectMeta`) | Use the 4-arg signature; SHA-256 is verified by the store. |
| Redaction placeholder | Prompt/blueprint text says `[REDACTED]` | `redact.Placeholder == "[redacted]"` | Assert `redact.Placeholder`; production uses the shared redactor. |
| Widget test path | Prompt test 6 is named `TestRaiseTrapDecisionOffloadsWidgetToBlobStore` | Only `ReportNodeOutcome` ever receives `WidgetHTML`; `RaiseTrapDecisionReq` has no widget field | Test named `TestReportNodeOutcomeOffloadsWidgetToBlobStore`, matching blueprint §4.3. |
| Daemon scrub test access | Prompt asks `daemon_test.go` to call `scrubDecisionRequest` | `daemon_test.go` is `package daemon_test`; the helper is unexported in `package daemon` | The test exercises the exact `session.DecisionRequest.Scrub` delegate the wrapper calls (wrapper is a one-line delegation) and asserts no field survives. |
| Integration fixture | Allowlist names only `node_test.go` | `node_integration_test.go` (build tag `integration`) constructs a `DecisionRequest` without `context` | Added the required `context` key so Tier 2 stays green; test-only, no production scope. |

## Verification Gate Output

Recorded after the final implementation pass:

```
$ gofmt -l .
(no output)

$ go vet ./...
(no output)

$ go test ./internal/session/... ./internal/worker/... ./internal/actor/node/... -count=1
ok  github.com/lonegunmanb/sofa/internal/session          1.359s
ok  github.com/lonegunmanb/sofa/internal/worker/daemon    0.708s
ok  github.com/lonegunmanb/sofa/internal/worker/runner    1.867s
ok  github.com/lonegunmanb/sofa/internal/worker/spec      0.120s
ok  github.com/lonegunmanb/sofa/internal/actor/node       0.053s

$ go test ./... -count=1
ok   <55 packages>
?    github.com/lonegunmanb/sofa/pkg/harnessplugin/v1  [no test files]
(exit status 0)
```

### QC negotiation round 1 (re-verified)

```
$ gofmt -l .
(no output)

$ go vet ./...
(no output)

$ go test ./internal/actor/node/ -run \
    'TestSubmitDecisionRejectsOversizedAnswerText|TestReportNodeOutcomeSkipsWidgetUploadForRejectedReports|TestReportNodeOutcomeOffloadsWidgetToBlobStore' \
    -count=1
ok  github.com/lonegunmanb/sofa/internal/actor/node

$ go test ./... -count=1
(exit status 0)
```

Round 1 repairs:

| Blocker | Repair |
| --- | --- |
| `DECISION-ANSWER-LIMIT` | `SubmitDecision` rejects a trimmed `answer_text` longer than `session.MaxDecisionAnswerTextBytes` before the trap/request-decision switch, so neither branch persists or re-injects an oversized answer. `TestSubmitDecisionRejectsOversizedAnswerText` covers at-limit accepted and limit+1 rejected with the card left `PENDING`. |
| `STALE-WIDGET-OFFLOAD` | `prepareDecisionWidget` now asks the read-only `decisionWidgetAcceptable` fence (`!Aborted`, current epoch, current lease) before any `blob.Store.Put`, and `discardDecisionWidget` deletes a blob written in the residual fence-to-lock race on the stale/stale-lease/aborted reject paths. `TestReportNodeOutcomeSkipsWidgetUploadForRejectedReports` proves both reject paths leave the store empty and create no card. |
