# 050c — Plan (node detail `after_steps` projection)

## 1. Design summary

The RunActor is already the single owner of the `after` chain and `GetRunState` already exposes
`NodeRunSummary.AfterSteps` for `worker`, every `dynamic_worker` instance, and `merge`. This slice
therefore only adds a transport-level projection in `internal/server`:

```
GET /api/v1/runs/{run_id}/nodes/{node_id}
        │
        ▼
handleGetNode → GetRunState → findNodeSummary
        │
        ├─ (existing) NodeDetailResponse fields incl. Summary, checkpoints, …
        │
        └─ detail.AfterSteps = formatAfterSteps(sum.AfterSteps, reveal)
                 │
                 ├─ sort by Index ascending (stable, persisted order preserved)
                 ├─ decode *run.WireValue via DecodeWireValue()
                 ├─ nil / unknown / decode error → omit Output
                 ├─ isSensitive && !reveal → Output = "<sensitive>", OutputMasked = true
                 └─ else Output = renderCtyValue(val, reveal)
```

No route change (`server.go` already registers the route), no Actor call, no HCL change, no
`applyeval` change, no `golden` re-implementation.

## 2. Files

- `internal/server/handlers.go`
  - `AfterStepView` DTO.
  - `NodeDetailResponse.AfterSteps []AfterStepView \`json:"after_steps,omitempty"\``.
  - pure helper `formatAfterSteps(steps []run.AfterStepRecord, reveal bool) []AfterStepView`.
  - `handleGetNode`: compute `reveal` from `?reveal_sensitive=true` (same
    `strings.EqualFold(strings.TrimSpace(...))` idiom as `handleGetRun`) and assign the projection
    when the chain is non-empty. The existing `sum.Kind == "worker"` NodeActor branch is untouched.
- `internal/server/server_test.go` — the four Tier 1 tests (§5 of `spec.md`).
- `specs/050c-server-node-after-steps-api/` — this artifact set.

## 3. Why this is not a re-implementation of `golden`

`golden` owns HCL decoding, `variable`/`locals`/`for_each`/`depends_on`/`precondition`/`dynamic`,
DAG construction, and `SensitiveMark` propagation. This slice only *reads* sensitivity metadata
that is already encoded in `run.WireValue` (`Sensitive`, `HasMarks`, `SensitivePaths`) and decodes
it with the existing `run.WireValue.DecodeWireValue()` helper, checking the existing
`golden.SensitiveMark` value. No mark computation, traversal, or mark-aware evaluation is written
here. Output rendering reuses `renderCtyValue`, which the run detail endpoint already uses.

## 4. Ordering and omission rules

- Source: `Summary.AfterSteps` only. The NodeActor mirror is never consulted; it is a best-effort
  read model and `merge` has no NodeActor. Absent/partial mirrors can therefore never break the
  endpoint.
- Order: `sort.SliceStable` on a copied slice by `Index`; equal indices keep persisted order.
  No deduplication.
- Empty chain: `formatAfterSteps` returns `nil`, so `omitempty` drops the key entirely.
- Empty optional strings (`updated_url`, `updated_branch`, `updated_sha`, `error_message`,
  `kind`, `address`) are omitted via `omitempty`.

## 4.1 Summary sanitization (security deviation, shape-preserving)

Red test T-R3 proved that the embedded `summary.after_steps[].output` wire values also contain the
sensitive plaintext. Contract rule "the plaintext MUST NOT appear anywhere in the response body"
wins over the "summary unchanged" wording for this one case. `handleGetNode` therefore renders a
copy of the summary (`sanitizeSummaryAfterSteps`) where an embedded sensitive output is replaced by
a `<sensitive>` wire value and an undecodable output is dropped (`nil`). Every other summary field
and the summary object shape stay identical; `?reveal_sensitive=true` returns the untouched
summary. Non-sensitive nodes are byte-for-byte unchanged.

## 5. Masking state machine (per step)

| `Output` | decoded value | reveal | result |
|----------|---------------|--------|--------|
| `nil` | — | any | no `output` |
| `Unknown` | — | any | no `output` |
| decode error | — | any | no `output` (error ignored) |
| decodes, `isSensitive` | any | `false` | `output = "<sensitive>"`, `output_masked = true` |
| decodes, `isSensitive` | any | `true` | `renderCtyValue(val, true)` |
| decodes, not sensitive | known | any | `renderCtyValue(val, reveal)` |
| decodes, not sensitive | unknown/null | any | no `output` |

`isSensitive := w.Sensitive || w.HasMarks || len(w.SensitivePaths) > 0 ||
(val != cty.NilVal && val.HasMarkDeep(golden.SensitiveMark))` — conservative: a nested sensitive
path masks the whole step output by default, which guarantees the plaintext cannot leak.

## 6. Constitution Check

- Spec-First: artifacts authored before tests/code.
- TDD: four failing tests precede implementation; Red output recorded.
- Pure core / boundaries: change is pure DTO formatting inside the transport package; no new
  external dependency, no Tier 2 test.
- Runtime enforcement: masking is deterministic Go code, not prompt trust.
- No `golden` re-implementation (see §3). No unrelated refactor.

## 7. Complexity tracking

None. The change is one DTO, one helper, one handler assignment, and four tests.

## 8. Non-goals

- No mutation of `internal/actor/*`; if a Red test proves the summary path insufficient, the
  smallest projection change would be documented here — no such need was found.
- No pagination, filtering, or new query parameters beyond the existing `reveal_sensitive`.
- No frontend consumption change.
