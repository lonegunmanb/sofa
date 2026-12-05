# Data Model: 081a Decision Card Frontend Shapes

All field names below are byte-for-byte aligned with the Go JSON tags. Every new `DecisionCard`
field is optional on the client so old fixtures and existing consumers keep compiling.

## `DecisionCategory`

```ts
type DecisionCategory =
  | 'security'
  | 'architecture'
  | 'schema-api'
  | 'env-compat'
  | 'product-ux'
  /** Host-only category auto-assigned to trap/release-gate cards. */
  | 'release-gate'
```

## `DecisionQuestion`

Mirrors `session.DecisionQuestion` (`internal/session/diary.go`).

```ts
interface DecisionQuestion {
  id: string
  question: string
  options?: string[]
  option_hints?: Record<string, string>
  multi_select?: boolean
}
```

## `DecisionAnswer`

Mirrors `node.DecisionAnswer`.

```ts
interface DecisionAnswer {
  selected_options?: string[]
  text?: string
}
```

## `DecisionContextSnapshot`

Mirrors `node.DecisionContextSnapshot`.

```ts
interface DecisionContextSnapshot {
  node_kind: string
  work_branch?: string
  commit_sha?: string
  last_checkpoint_seq: number
  completed?: string[]
  test_evidence?: string[]
  recent_human_context?: string
}
```

## `DecisionCard` additions

| Field | Type | Source |
| --- | --- | --- |
| `category` | `DecisionCategory` | 080a protocol |
| `tags` | `string[]` | 080a protocol |
| `recommended_reason` | `string` | 080a protocol |
| `option_hints` | `Record<string, string>` | 080a protocol |
| `has_widget` | `boolean` | 080b offload |
| `widget_blob_key` | `string` | 080b offload |
| `widget_sha256` | `string` | 080b offload |
| `widget_html` | `string` | in-memory fallback only |
| `questions` | `DecisionQuestion[]` | 080a protocol |
| `answers` | `Record<string, DecisionAnswer>` | 080a protocol |
| `snapshot` | `DecisionContextSnapshot` | host-observed |
| `namespace` | `string` | `decisionCardView` |
| `priority` | `'P0' \| 'P1' \| 'P2' \| string` | `decisionCardView` |
| `blocking_count` | `number` | `decisionCardView` |
| `blocking_nodes` | `string[]` | `decisionCardView` |

## `RespondDecisionPayload`

```ts
interface RespondDecisionPayload {
  run_id?: string
  node_addr?: string
  selected_option?: string
  answer_text?: string
  /** 080a structured answers keyed by question id. */
  answers?: Record<string, DecisionAnswer>
}
```

Legacy single-question cards keep emitting `selected_option`/`answer_text`; structured cards emit
only `run_id`, `node_addr`, and `answers`.

## Client helpers

```ts
interface DecisionWidgetTicket {
  ticket: string
  expires_at: string
}

getDecision(id: string, opts?: { runId?: string; nodeAddr?: string }): Promise<DecisionCard>
mintDecisionWidgetTicket(runId: string, cardId: string, nodeAddr?: string): Promise<DecisionWidgetTicket>
buildDecisionWidgetUrl(runId: string, cardId: string, ticket?: string): string
listDecisions(params?: {
  run_id?: string
  status?: DecisionCardStatus | ''
  namespace?: string
  category?: DecisionCategory | ''
  tag?: string
  priority?: 'P0' | 'P1' | 'P2' | string
  excludeWidgets?: boolean
}): Promise<DecisionCard[]>
```

## Component-local UI state (not persisted)

| State | Type | Purpose |
| --- | --- | --- |
| `questionDrafts` | `Record<string, { selected: string[]; text: string }>` | per-question selection/note |
| `widgetExpanded` | `boolean` | initial `true` only for `PENDING` cards with a widget |
| `widgetSrc` | `string` | ticketed content URL; empty means unmounted |
| `widgetFallbackHtml` | `string` | inline `widget_html` used only after a mint failure |
| `widgetHeight` | `number` | clamped 140–560 px |
| `lastResizeAppliedAt` | `number` | 150 ms throttle timestamp |
