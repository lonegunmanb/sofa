# Contract: `sofa_request_decision` and the Decision Card Wire Format

## 1. Tool JSON schema (exact, as returned by `requestDecisionSchemaJSON`)

```json
{
  "additionalProperties": false,
  "properties": {
    "category": {
      "description": "Machine-triageable classification. Use architecture when unsure.",
      "enum": [
        "security",
        "architecture",
        "schema-api",
        "env-compat",
        "product-ux"
      ],
      "type": "string"
    },
    "context": {
      "description": "Why this decision is needed now and what constrains it. Required, at least 8 characters.",
      "type": "string"
    },
    "option_hints": {
      "additionalProperties": {
        "type": "string"
      },
      "type": "object"
    },
    "options": {
      "items": {
        "type": "string"
      },
      "maxItems": 16,
      "type": "array"
    },
    "question": {
      "type": "string"
    },
    "questions": {
      "items": {
        "additionalProperties": false,
        "properties": {
          "id": {
            "type": "string"
          },
          "multi_select": {
            "type": "boolean"
          },
          "option_hints": {
            "additionalProperties": {
              "type": "string"
            },
            "type": "object"
          },
          "options": {
            "items": {
              "type": "string"
            },
            "maxItems": 16,
            "type": "array"
          },
          "question": {
            "type": "string"
          }
        },
        "required": [
          "id",
          "question"
        ],
        "type": "object"
      },
      "maxItems": 10,
      "type": "array"
    },
    "recommended": {
      "type": "string"
    },
    "recommended_reason": {
      "description": "One sentence explaining the recommendation so the operator can judge it.",
      "type": "string"
    },
    "tags": {
      "description": "Up to 3 lowercase kebab-case labels, e.g. s3-zero-cred.",
      "items": {
        "type": "string"
      },
      "maxItems": 3,
      "type": "array"
    },
    "widget_html": {
      "description": "Optional self-contained HTML preview; it is offloaded to the blob store before persistence.",
      "type": "string"
    }
  },
  "required": [
    "question",
    "context",
    "category"
  ],
  "type": "object"
}
```

`release-gate` is deliberately absent from `enum`: it is host-injected by `trap "human"` cards only.

## 2. Rejection messages (stable substrings)

| Condition | Message substring |
| --- | --- |
| missing/short context | `decision context is required: it must explain the choice in at least 8 non-whitespace characters` |
| forged host-only category | `is host-only: only a host trap decision may declare it` |
| unknown category | `must be one of security, architecture, schema-api, env-compat, product-ux` |
| too many tags | `decision accepts at most 3 tags` |
| malformed tag | `must match ^[a-z0-9][a-z0-9-]{0,23}$` |
| oversized widget | `decision widget_html exceeds 262144 bytes` |
| duplicate/invalid question id | `duplicate` / `must match ^[a-zA-Z0-9_-]{1,64}$` |
| too many questions | `decision accepts at most 10 questions` |
| too many options | `accepts at most 16 options` |
| duplicate option | `duplicates` |
| hint for unknown option | `is not a declared option` |
| unknown answer question id | `unknown question ID` |
| note too large | `exceeds 4096 bytes` |
| undeclared answer option | `is not declared for question` |
| multi-select overflow | `is single-select; select at most one option` |
| empty structured answers | `at least one answer is required for one of: <ids>` |
| oversized legacy answer | `answer_text exceeds 16384 bytes` |

## 3. Persisted `DecisionCard` example

```json
{
  "card_id": "3c9a…",
  "run_id": "run-1",
  "node_addr": "worker.impl",
  "epoch": 3,
  "kind": "request_decision",
  "status": "PENDING",
  "question": "How should artifacts be signed?",
  "context": "The new upload path serves presigned URLs with no static credentials.",
  "category": "security",
  "tags": ["s3-zero-cred", "presigner"],
  "recommended": "presign-only",
  "recommended_reason": "Keeps the least-privilege zero-credential model.",
  "options": ["presign-only", "static-key"],
  "option_hints": {"presign-only": "no stored secret", "static-key": "requires rotation"},
  "questions": [
    {"id": "storage", "question": "Where do artifacts live?", "options": ["s3", "local"], "option_hints": {"s3": "zero-cred presign"}, "multi_select": false},
    {"id": "guards", "question": "Which guards do we enable?", "options": ["csp", "ticket", "origin-cluster"], "multi_select": true}
  ],
  "has_widget": true,
  "widget_blob_key": "runs/run-1/decisions/3c9a…/widget.html",
  "widget_sha256": "9f2c…",
  "snapshot": {
    "node_kind": "worker",
    "work_branch": "sofa/run-1/worker.impl",
    "commit_sha": "2222222222222222222222222222222222222222",
    "last_checkpoint_seq": 4,
    "completed": ["wired presign path", "added CSP header"],
    "test_evidence": ["go test ./internal/blob/... ok"],
    "recent_human_context": "Please keep the zero-credential isolation."
  },
  "created_at": "2026-12-05T06:00:00Z",
  "updated_at": "2026-12-05T06:00:00Z"
}
```

`widget_html` is empty on the persisted card whenever the blob write succeeded. With no `BlobStore`
injected (in-memory unit tests) the card keeps `widget_html` as a fallback.

## 4. Fenced wake-up (`formatDecisionInterjection`)

Answered multi-question card — exactly one fence, declaration order, one blank line between blocks:

```
<human_decision_response card_id="3c9a…">
question_id: storage
question: Where do artifacts live?
answer: s3

question_id: guards
question: Which guards do we enable?
answer: csp, ticket — also keep no-referrer
</human_decision_response>
```

Rules:

- `answer` is the joined `selected_options` plus an em-dash-joined note, or `(blank)` when the
  operator left that question unanswered.
- Legacy single-question cards keep the pre-existing `Human decision (...)` / `Human response (...)`
  text and gain no fence.
- Cards without declared questions never render a fence.

## 5. `SubmitDecision` request example

```json
{
  "card_id": "3c9a…",
  "answers": {
    "storage": {"selected_options": ["s3"]},
    "guards": {"selected_options": ["csp", "ticket"], "text": "also keep no-referrer"}
  }
}
```
