# 050c — Tasks (TDD ordered)

Rule: every failing test task comes **before** its implementation task. A box is ticked only when
its test (or gate) is green.

## Phase 0 — Spec artifacts

- [x] T000 Create `spec.md`, `plan.md`, `data-model.md`,
      `contracts/node-detail-after-steps.md`, `tasks.md`, `quickstart.md`.

## Phase 1 — Red (failing tests first)

- [x] T001 (test) `TestServer_NodeDetailExposesAfterStepsSummary` — seed a `worker.build` summary
      with two `AfterSteps` records; assert top-level `after_steps` length 2, ordered by `index`,
      with `address`/`kind`/`status`/`updated_url`/`updated_branch`/`updated_sha`/`error_message`.
- [x] T002 (test) `TestServer_NodeDetailOmitsAfterStepsWhenAbsent` — chainless `worker` and
      `merge` hosts; assert status 200 and that the decoded JSON object has no `after_steps` key.
- [x] T003 (test) `TestServer_NodeDetailRedactsSensitiveAfterStepOutput` — sensitive step masks to
      `<sensitive>` with `output_masked=true` and no plaintext leak anywhere in the body; plain
      step renders its value; `?reveal_sensitive=true` returns plaintext.
- [x] T004 (test) `TestServer_NodeDetailToleratesUndecodableAfterStepOutput` — corrupt `TypeJSON`
      yields 200, the step is present, and `output` is absent.
- [x] T005 (red evidence) Run `go test ./internal/server/ -run 'TestServer_NodeDetail' -count=1`
      and record the exact failure (missing/empty top-level `after_steps`), proving Red.

## Phase 2 — Green (minimal implementation)

- [x] T006 (impl) Add `AfterStepView` and
      `NodeDetailResponse.AfterSteps []AfterStepView` (`json:"after_steps,omitempty"`).
- [x] T007 (impl) Add pure `formatAfterSteps([]run.AfterStepRecord, reveal bool) []AfterStepView`
      in `internal/server/handlers.go`: stable sort by `Index`, nil/unknown/decode-error output
      omission, conservative sensitivity masking via `sensitiveMaskLiteral`, otherwise
      `renderCtyValue`.
- [x] T008 (impl) In `handleGetNode`, read `?reveal_sensitive=true` exactly like `handleGetRun` and
      assign `detail.AfterSteps` when the chain is non-empty; leave the `worker` NodeActor branch
      and every existing field untouched.

## Phase 3 — Refactor & gates

- [x] T009 (gate) `gofmt -l .` prints nothing; `go vet ./...` clean.
- [x] T010 (gate) `go test ./... -count=1` green (Tier 1 only; no integration/frontend tests).
- [x] T011 (gate) Re-run `go test ./internal/server/ -run 'TestServer_NodeDetail' -count=1 -v` and
      confirm all four tests pass.
- [x] T012 (gate) Confirm the diff is limited to `internal/server/handlers.go`,
      `internal/server/server_test.go`, and `specs/050c-server-node-after-steps-api/`.

## Red evidence log

Observed with `go test ./internal/server/ -run 'TestServer_NodeDetail' -count=1` **before** implementation:

```
--- FAIL: TestServer_NodeDetailExposesAfterStepsSummary
    "[]" should have 2 item(s), but has 0
--- FAIL: TestServer_NodeDetailRedactsSensitiveAfterStepOutput
    response body should not contain "super-secret-value"
    "[]" should have 2 item(s), but has 0
--- FAIL: TestServer_NodeDetailToleratesUndecodableAfterStepOutput
    "[]" should have 1 item(s), but has 0
```

`TestServer_NodeDetailOmitsAfterStepsWhenAbsent` was vacuously green in Red (the key was absent because
the field did not exist yet); it guards the `omitempty` contract in Green.

After implementation all four tests pass:

```
--- PASS: TestServer_NodeDetailExposesAfterStepsSummary
--- PASS: TestServer_NodeDetailOmitsAfterStepsWhenAbsent (worker, merge)
--- PASS: TestServer_NodeDetailRedactsSensitiveAfterStepOutput
--- PASS: TestServer_NodeDetailToleratesUndecodableAfterStepOutput
```
