# Data Model: Decision Protocol Upgrade (080a)

## Session protocol (`internal/session/diary.go`)

### Quota constants

| Constant | Value | Meaning |
| --- | --- | --- |
| `MaxDecisionWidgetHTMLBytes` | `256 << 10` | widget HTML bytes |
| `MaxDecisionQuestionBytes` | `512` | question text bytes |
| `MaxDecisionContextBytes` | `8 << 10` | context bytes |
| `MinDecisionContextRunes` | `8` | minimum non-whitespace context runes |
| `MaxDecisionReasonBytes` | `1 << 10` | `recommended` / `recommended_reason` bytes |
| `MaxDecisionOptionHintBytes` | `512` | option-hint value bytes |
| `MaxDecisionOptionBytes` | `256` | option bytes |
| `MaxDecisionOptions` | `16` | options per card/question |
| `MaxDecisionQuestions` | `10` | questions per card |
| `MaxDecisionTags` | `3` | tags per card |
| `MaxDecisionAnswerTextBytes` | `16 << 10` | top-level answer text bytes |
| `MaxDecisionPerQuestionNoteByte` | `4 << 10` | per-question note bytes |

Regexes: `DecisionTagPattern = ^[a-z0-9][a-z0-9-]{0,23}$`,
`DecisionQuestionIDPattern = ^[a-zA-Z0-9_-]{1,64}$`.

### `DecisionCategory` (string)

| Constant | Value | Who may set |
| --- | --- | --- |
| `DecisionCategorySecurity` | `security` | agent |
| `DecisionCategoryArchitecture` | `architecture` | agent (default) |
| `DecisionCategorySchemaAPI` | `schema-api` | agent |
| `DecisionCategoryEnvCompat` | `env-compat` | agent |
| `DecisionCategoryProductUX` | `product-ux` | agent |
| `DecisionCategoryReleaseGate` | `release-gate` | host only |

### `DecisionQuestion`

| Field | JSON | Type | Rules |
| --- | --- | --- | --- |
| `ID` | `id` | string | `^[a-zA-Z0-9_-]{1,64}$`, unique per card |
| `Question` | `question` | string | non-blank, `<= 512 B` |
| `Options` | `options` | []string | `<= 16`, non-blank, `<= 256 B`, unique; >= 2 when present |
| `OptionHints` | `option_hints` | map[string]string | keys ⊆ `Options`, values non-blank `<= 512 B` |
| `MultiSelect` | `multi_select` | bool | requires declared options |

### `DecisionRequest` (additive)

| Field | JSON | Type | Rules |
| --- | --- | --- | --- |
| `Question` | `question` | string | required, non-blank, `<= 512 B` |
| `Context` | `context` | string | required for agents (>= 8 non-ws runes), `<= 8 KiB` |
| `Options` | `options` | []string | `<= 16`, non-blank, unique, `<= 256 B` each |
| `Recommended` | `recommended` | string | `<= 1 KiB` |
| `Category` | `category` | `DecisionCategory` | blank → `architecture`; 5 model values only |
| `Tags` | `tags` | []string | normalized, `<= 3`, regex |
| `RecommendedReason` | `recommended_reason` | string | `<= 1 KiB` |
| `OptionHints` | `option_hints` | map[string]string | keys ⊆ `Options` |
| `WidgetHTML` | `widget_html` | string | `<= 256 KiB` |
| `Questions` | `questions` | []`DecisionQuestion` | `<= 10` |

Transitions: `NormalizeAndValidate(true,false)` → accepted/rejected; `Scrub(fn)` → new value.

## Node card (`internal/actor/node`)

### `DecisionAnswer`

| Field | JSON | Type |
| --- | --- | --- |
| `SelectedOptions` | `selected_options,omitempty` | []string |
| `Text` | `text,omitempty` | string |

### `DecisionContextSnapshot`

| Field | JSON | Provenance |
| --- | --- | --- |
| `NodeKind` | `node_kind` | literal `worker` / `trap.human` |
| `WorkBranch` | `work_branch` | registered work branch for the newest epoch `<=` current |
| `CommitSHA` | `commit_sha` | explicit → newest complete checkpoint `FinalSHA` → `Dispatch.BaseSHA` |
| `LastCheckpointSeq` | `last_checkpoint_seq` | newest complete checkpoint `Seq` or `0` |
| `Completed` | `completed` | last `<= 3` entries, `<= 200 B` each |
| `TestEvidence` | `test_evidence` | last `<= 2` entries, `<= 200 B` each |
| `RecentHumanContext` | `recent_human_context` | newest non-archived human message, `<= 200 B` |

Never contains prompts, system/QC prompts, resolved env, secrets, or agent replies.

### `DecisionCard` (additive fields)

| Field | JSON | Type |
| --- | --- | --- |
| `Category` | `category,omitempty` | `session.DecisionCategory` |
| `Tags` | `tags,omitempty` | []string |
| `RecommendedReason` | `recommended_reason,omitempty` | string |
| `OptionHints` | `option_hints,omitempty` | map[string]string |
| `Questions` | `questions,omitempty` | []`session.DecisionQuestion` |
| `Answers` | `answers,omitempty` | map[string]`DecisionAnswer` |
| `HasWidget` | `has_widget,omitempty` | bool |
| `WidgetBlobKey` | `widget_blob_key,omitempty` | string |
| `WidgetSHA256` | `widget_sha256,omitempty` | string |
| `WidgetHTML` | `widget_html,omitempty` | string (fallback only) |
| `Snapshot` | `snapshot,omitempty` | `*DecisionContextSnapshot` |

Invariants: `HasWidget && WidgetBlobKey != ""` ⇒ `WidgetHTML == ""`. `Answers` keys ⊆ `Questions[].ID`.
Deep clone covers all of the above.

### `SubmitDecisionReq` (additive)

| Field | JSON | Type | Rules |
| --- | --- | --- | --- |
| `Answers` | `answers,omitempty` | map[string]`DecisionAnswer` | known ids only; `Text <= 4 KiB`; options must be declared; `<= 1` selection on single-select; at least one non-empty answer |

Legacy `SelectedOption`/`AnswerText` remain valid for cards with no `Questions`. `AnswerText` is
enforced against `MaxDecisionAnswerTextBytes` (16 KiB) after trimming, for **both** the trap and the
request-decision/pause branches, before the card is mutated: an oversized answer returns a wrapped
`ErrInvalidDecision` naming `answer_text` and the limit, and leaves the card `PENDING` with no
decision-response entry and no queued interjection. `SelectedOption` is unchanged (it must match a
declared option, which is already bounded by `MaxDecisionOptionBytes`).
