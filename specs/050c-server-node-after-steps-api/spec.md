# 050c — Expose `after_steps` on the node detail REST API (spec)

Parent blueprint: `docs/stage5/050-after-action-chain-in-worker-and-merge.md` §1.3 (public
node-detail trajectory) and §2 (`internal/server/{handlers.go,server_test.go}`).
Upstream dependencies (already merged): `specs/050a-applyeval-after-chain`,
`specs/050b-actor-after-chain-state-machine`.

## 1. Purpose

Operators must be able to see, from `GET /api/v1/runs/{run_id}/nodes/{node_id}`, the serial
`after` chain that a host node ran (or is running) after its own main work: step order, address,
kind, status, (redacted) output, and the `updated_url` / `updated_branch` / `updated_sha` that the
step reported. Today the RunActor already persists this chain and `GetRunState` already copies it
into `NodeRunSummary.AfterSteps`, but the node detail response only exposes it nested inside
`summary`; there is no stable top-level projection. This slice adds that projection — backend
only.

## 2. Scope

In scope:

- Additive top-level `after_steps` array on `NodeDetailResponse`.
- Projection from the authoritative `run.NodeRunSummary.AfterSteps` (no new Actor call).
- Sensitive-output masking default plus `?reveal_sensitive=true` operator opt-in.
- Omission of `after_steps` for nodes without a chain and omission of undecodable outputs.

Out of scope / non-goals:

- No HCL contract change, no `internal/applyeval` change, no after-chain state machine change.
- No route change (`internal/server/server.go` already registers the node detail route).
- No `web/` change, no Tier 2 integration test (no real external boundary is touched).
- No re-implementation of any `golden` capability: sensitivity marks are consumed through the
  `golden.SensitiveMark` constant and existing `run.WireValue` helpers only.

## 3. Mandatory reading (cited)

- `AGENTS.md` §2 anti-monolith sizing (single, surgical backend projection), §3 Spec-First (no
  spec/no code; this document precedes implementation), §4 mandatory Red→Green→Refactor and
  Tier 1 `go test ./...`, §5 never re-implement `golden` and keep domain packages transport-free
  (the projection lives in the transport package `internal/server`).
- `.specify/memory/constitution.md` Principles I (Spec-First), II (strict TDD), III (pure core
  and real-dependency boundaries; this change is pure DTO formatting, no new boundary), IV
  (runtime enforcement: masking is deterministic server code, never prompt-trusted), and the
  `gofmt` / `go vet ./...` / `go test ./...` quality gates.
- `docs/stage5/README.md` and `docs/stage5/050-after-action-chain-in-worker-and-merge.md` §1.3
  (node detail trajectory), §2 (`internal/server/{handlers.go,server_test.go}`), §3.2 step 5
  (host final SHA/branch update), §4.
- `docs/architecture-contract.md` REST section: `GET /api/v1/runs/{run_id}/nodes/{node_id}` is the
  frozen node-detail contract.
- `specs/050a-applyeval-after-chain/spec.md`,
  `specs/050a-applyeval-after-chain/contracts/after-eval.md` (step index/kind/address meaning).
- `specs/050b-actor-after-chain-state-machine/spec.md`,
  `specs/050b-actor-after-chain-state-machine/contracts/after-chain.md`,
  `specs/050b-actor-after-chain-state-machine/data-model.md` (authoritative `AfterStepRecord`,
  mirror split).
- `specs/049b-github-pr-client-and-handler/spec.md`,
  `specs/049b-github-pr-client-and-handler/contracts/github-pr-action.md` (`pr_url` / `pr_number`
  output semantics behind `updated_url`).

## 4. Investigated current state (verified before coding)

- `internal/actor/run/types.go:111` — `NodeRunSummary` already carries
  `AfterSteps []AfterStepRecord` with `json:"after_steps,omitempty"`.
- `internal/actor/run/types.go:116` — `run.AfterStepRecord{Index, Address, Kind, Status, Output
  *WireValue, UpdatedURL, UpdatedBranch, UpdatedSHA, ErrorMessage}`.
- `internal/actor/run/run_actor.go` `GetRunState` clones `rec.AfterSteps` into every
  `NodeRunSummary`, including `worker`, `dynamic_worker` instance records, and `merge` hosts.
  This is authoritative; no new projection field is needed.
- `internal/actor/node/types.go:490` — `node.AfterStepRecord` mirror (`Output json.RawMessage`) and
  `GetNodeStateResp.AfterSteps` exist as a best-effort fallback, not authoritative.
- `internal/server/handlers.go:341` — `NodeDetailResponse` embeds `Summary *run.NodeRunSummary`,
  so `after_steps` currently leaks only nested inside `summary`.
- `internal/server/handlers.go` `handleGetNode` fetches run state, resolves `findNodeSummary`, and
  only calls `GetNodeState` for `sum.Kind == "worker"`; `merge` hosts have no NodeActor.
- Redaction primitives to reuse: `sensitiveMaskLiteral` (`handlers.go:47`),
  `formatRunOutputs`/`renderCtyValue` (`handlers.go`), `run.WireValue.DecodeWireValue()`, and
  `golden.SensitiveMark`.
- `internal/server/server_test.go:46` `memBackend.GetRunState` returns a shallow copy of the seeded
  run state; `GetNodeState` returns `run.ErrNodeNotFound` for missing entries (tolerated by the
  handler).

## 5. User stories

### US-1 — worker with an `after` chain

As an operator I open a `worker` node that ran `after = [action.github_pr.upsert_pr,
action.tool.notify]` and see both steps in order with addresses, kinds, statuses, output, and the
last step's updated URL/branch/SHA.

### US-2 — `dynamic_worker` instance

Each expanded instance is its own host record, so its detail view shows only its own chain
(no cross-instance mixing), because the projection is per `NodeRunSummary`.

### US-3 — `merge` host

A `merge` host has no NodeActor; its chain is still visible because the projection reads the run
summary, not `GetNodeState`.

### US-4 — node without a chain

A `worker` or `merge` with no `after` emits no `after_steps` key at all (not `null`, not `[]`).

### US-5 — sensitive output

By default a sensitive step output is `<sensitive>` with `output_masked = true`, and the plaintext
never appears in the response body. `?reveal_sensitive=true` returns the plaintext exactly like
`GET /api/v1/runs/{run_id}`.

### US-6 — unavailable output

If a step output is absent, unknown, or has a corrupt encoding, the step is still returned with
the rest of its fields and no `output`; the node detail never 500s because of one bad step.

## 6. Acceptance matrix

| # | Requirement | Test |
|---|-------------|------|
| A1 | Top-level `after_steps`, ordered by `index`, all required fields from `Summary.AfterSteps` | `TestServer_NodeDetailExposesAfterStepsSummary` |
| A2 | No `after_steps` key for chainless `worker` and `merge`; status 200 | `TestServer_NodeDetailOmitsAfterStepsWhenAbsent` |
| A3 | Default masking of sensitive output, no plaintext leak, plain output rendered, `?reveal_sensitive=true` opt-in | `TestServer_NodeDetailRedactsSensitiveAfterStepOutput` |
| A4 | Corrupt/undecodable output does not fail the request and emits no `output` | `TestServer_NodeDetailToleratesUndecodableAfterStepOutput` |
| A5 | Existing `summary` / `checkpoints` / `decision_cards` response fields unchanged (additive only) | Existing `TestNode*` / `TestGetNode_*` suites remain green |

## 7. Success criteria

- All §6 tests pass after Red evidence was observed.
- `gofmt -l .` empty, `go vet ./...` clean, `go test ./... -count=1` green.
- Response contract matches `contracts/node-detail-after-steps.md` exactly.
