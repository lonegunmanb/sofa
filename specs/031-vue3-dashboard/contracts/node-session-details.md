# Contract: Node Inspector Session Details (`007-webui-session-details`)

Scope: `GET /api/v1/runs/{run_id}/nodes/{node_addr}` additive `worker_session`, `qc_session`, and
`active_phase` fields. Field sources, inheritance rules, phase vocabulary, usage aggregation, and
omission semantics are frozen below. This slice does not change the execution-log endpoints,
`web/src/lib/logStream.ts`, or any `006` behavior.

## 1. Wire shape

```jsonc
{
  "run_id": "run-1",
  "node_addr": "worker.docs",
  "current_epoch": 2,
  "status": "RUNNING",
  "worker_session": {
    "model": "gpt-5",
    "profile": "default",
    "reasoning_effort": "high",
    "model_provider": "model_provider.openai",
    "harness": "harness.copilot",
    "sandbox": "sandbox.container",
    "configured": true,
    "runtime": {
      "active_phase": "qc",
      "session_id": "sess-worker-2",
      "round": 2,
      "usage": {
        "input_tokens": 1200,
        "output_tokens": 340,
        "reasoning_tokens": 90,
        "cache_read_tokens": 500
      }
    }
  },
  "qc_session": {
    "model": "gpt-5-mini",
    "profile": "default",
    "reasoning_effort": "high",
    "model_provider": "model_provider.openai",
    "harness": "harness.copilot",
    "sandbox": "sandbox.container",
    "max_qc_rounds": 3,
    "configured": true,
    "runtime": { "session_id": "sess-qc-1", "round": 1 }
  },
  "active_phase": "qc"
}
```

All new fields are optional. `qc_session` is omitted (never `{}`) when the node declares no `qc`
block. `runtime`, `runtime.session_id`, `runtime.round`, and `runtime.usage` are independently
omitted when unavailable.

## 2. Field sources (configured)

| Field | Source |
|---|---|
| `worker_session.model` | `Dispatch.Worker.Model` |
| `worker_session.profile` | `Dispatch.Worker.Profile` |
| `worker_session.reasoning_effort` | `Dispatch.Worker.ReasoningEffort` |
| `worker_session.model_provider` | `address` of `Dispatch.Worker.ModelProvider` |
| `worker_session.harness` | `address` of `Dispatch.Worker.Harness` |
| `worker_session.sandbox` | `address` of `Dispatch.Worker.Sandbox` |
| `qc_session.*` | `spec.EffectiveQCSettings(Dispatch.Worker)` (see §3) |
| `qc_session.max_qc_rounds` | `Dispatch.Worker.QC.MaxQCRounds` |
| `configured` | `true` for both emitted summaries |

Address extraction returns `""` for `cty.NilVal`, null, unknown, or non-object values, and for
objects without a string `address` attribute. `Dispatch == nil` → both summaries omitted.
`Dispatch.Worker.QC == nil` → only `qc_session` omitted.

## 3. Inheritance (must match the runner exactly)

`spec.EffectiveQCSettings(worker)` is the single implementation; `runQCRound` and the node summary
both call it.

| Setting | Rule |
|---|---|
| `model` | `qc.model` when non-blank, else `worker.model` |
| `profile` | `qc.profile` when non-blank, else `worker.profile` |
| `reasoning_effort` | `qc.reasoning_effort` when non-blank, else `worker.reasoning_effort` |
| `model_provider` | QC reference when `qc.ModelProviderSet`, else the worker reference; an explicitly null QC reference clears it (`""`) |
| `harness` | QC reference when its address is non-empty, else the worker reference |
| `sandbox` | QC reference when its address is non-empty, else the worker reference |

When `worker.QC == nil`, `EffectiveQCSettings` returns the worker values verbatim (used only for
parity tests; the summary is not emitted in that case).

## 4. Runtime status (best-effort, read-only)

Source: the current-epoch JSONL archive `daemon.NodeLogBlobKey(run_id, canonical_node_addr, epoch)`.

- Each line is decoded as `daemon.LogEvent`; malformed lines are skipped.
- Phase vocabulary: `worker` role → `work`, `qc` → `qc`, `gatekeeper` → `gatekeeper`. Events with
  any other/empty `session_role` are ignored for attribution.
- `active_phase` = role of the chronologically last attributed event (line order). It is emitted
  both top-level (`active_phase`) and inside each `runtime` object
  (`runtime.active_phase`) so a single card can render it standalone.
- Per role: `session_id` = latest non-empty `session_id`; `round` = latest non-zero `round`;
  `usage` = element-wise sum of `input_tokens`, `output_tokens`, `reasoning_tokens`,
  `cache_read_tokens` across events with `kind == "assistant_usage"` and non-nil `usage`.
- A role with no attributed events produces no runtime entry. If no role produced any runtime
  entry, `runtime` is omitted.

Failure semantics: `blob.ErrNotFound`, empty content, unreadable stream, or any parse failure MUST
leave runtime status nil and MUST still return `200 OK` with the configured summaries.

## 5. Frontend contract

`web/src/components/NodeInspectorDrawer.vue` renders:

- **Worker Session** card (`data-testid="worker-session-card"`), always when `detail.worker_session`
  is present: model, profile, reasoning effort, model provider, harness, sandbox; then, when
  `detail.active_phase` exists, the node phase (`data-testid="session-phase"`), and when `runtime`
  exists the latest session id, current round, and token usage
  (`data-testid="worker-session-usage"`).
- **QC Session** card (`data-testid="qc-session-card"`) with the same fields plus `max_qc_rounds`,
  rendered only when `detail.qc_session` is present. Token usage uses
  `data-testid="qc-session-usage"`.
- No token-usage block is rendered when `runtime.usage` is absent. The existing log viewer,
  checkpoints, diary, interjection, and artifact behavior is unchanged.
