# Tasks — Issue #106

**Input**: `spec.md`, `plan.md`

## TDD Order

- [ ] T001 Red: add unit tests in `internal/actor/run` for nib terminal adoption recording candidate
  branch/SHA and NOT marking `SUCCEEDED` before `sofa/work/...` promotion confirmation.
- [ ] T002 Red: add failure-path test proving a failed promotion leaves the node non-`SUCCEEDED` and does
  not dispatch downstream `worker.b`.
- [ ] T003 Red: add idempotency/rerun test proving a confirmed promotion is not pushed twice and a lost
  in-flight callback reconciles the remote tip.
- [ ] T004 Red: add test proving `attemptScope` / merge dispatch preserves exact
  `sofa/base/<run>/<node>` without `/g<gen>-a<att>` while candidate/work refs remain scoped.
- [ ] T005 Red: add real bare-local-Git integration test for chained `worker.a -> worker.b` over nib
  terminal adoption, including negative promotion failure case.
- [ ] T006 Red: add real bare-local-Git integration test for a `merge` node consuming multiple nib worker
  branches, asserting exact `sofa/base/<run>/<node>` fetch and published `sofa/work/<run>/<node>`.
- [ ] T007 Green: implement candidate outcome propagation and durable nib promotion gate in
  `internal/actor/run` (`nib_terminal_ack.go`, `work_promotion.go`, `run_actor.go`, `task_dispatcher.go`).
- [ ] T008 Green: align merge base ref dispatch/execution (`internal/worker/runner`, `internal/actor/run`).
- [ ] T009 Compatibility: verify existing legacy worker/merge tests and CLI/JSON contracts remain green.
- [ ] T010 Verify: run targeted `go test -race -count=1` for changed packages, `golangci-lint run` for
  changed packages, and `go run ./cmd/nibboundary ./nib/...` if `nib/` is touched.
