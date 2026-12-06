# Implementation Plan: Slice 115a

**Branch**: `115a-caller-source-fencing-and-lineage-state`
**Spec**: `specs/115a-caller-source-fencing-and-lineage-state/spec.md`
**Blueprint**: `docs/stage8/115a-caller-source-fencing-and-lineage-state.md` (§1.1, §3, §4.1, §4.2, §5.1)

## Constitution Check

| Principle | Status | Notes |
|-----------|--------|-------|
| I. Spec-first, no code before spec | PASS | `spec.md`/`plan.md`/`research.md`/`data-model.md`/`contracts/`/`quickstart.md`/`tasks.md` written before any production edit |
| II. Strict TDD (Red before Green) | PASS | Go tests authored and observed failing first; RED evidence recorded in `tasks.md` before implementation |
| III. Pure core & boundary isolation | PASS | `CallerSource`, `SanitizeClientName` and `FormatInterjectionForLLM` are pure value/string functions in `internal/session`; no new I/O, no new interfaces |
| IV. Runtime enforcement over prompt trust | PASS | the fence is defense-in-depth *for the sandboxed LLM only*; the real gates (`ErrInvalidState` on MCP auto-answer, `RecentHumanContext` isolation) are deterministic state checks in sub-slice 2 |
| V. Single-node / distributed parity | PASS | the same `session.CallerSource` value flows through `LocalNodeControlPlane` and `NodeActor`; `worker_runner.mergePendingInterjections` normalizes on both paths |
| VI. Research-first & surgical sizing | PASS | one blueprint split into 3 independently verifiable sub-slices; upstream behaviour inspected first (`gates.go`, `runner.go`, `worker_runner.go`, `diary.go`) |
| Legacy JSON compatibility | PASS | zero-value `CallerSource{}` ⇒ human; no migration |
| No `golden` re-implementation | PASS | no HCL/variable/DAG code touched |
| No git operations by the agent | PASS | host owns checkpoints/commits; no git command run |

No violations; **Complexity Tracking** is empty.

## Exact Files

| File | Change |
|------|--------|
| `internal/session/diary.go` | `CallerKind`, `CallerSource`, `EffectiveKind`, `Normalize`, `SanitizeClientName`, `FormatInterjectionForLLM`; `Source` on `HumanInterjection` + `ConversationEntry`; MCP headings in `writeConversationEntry` |
| `internal/session/gates.go` | `formatInterjectionsContext`: per-item `FormatInterjectionForLLM` + `[Board Interjection]` header when any item is MCP |
| `internal/session/runner.go` | `mergePreTurnInterjections`: per-item `FormatInterjectionForLLM` + `## Latest Board Messages` header when the batch has MCP |
| `internal/worker/runner/worker_runner.go` | `mergePendingInterjections`: copy `item.Source.Normalize()` into synthesized entries |
| `internal/session/gates_test.go` | `TestCallerSource_SanitizeAndInterjectionPromptFencing` |
| `internal/worker/runner/export_test.go` | `MergePendingInterjectionsForTest` |
| `internal/worker/runner/runner_test.go` | `TestMergePendingInterjectionsPreservesCallerSource` |
| `internal/actor/node/types.go` | sub-slice 2: `Source` on `EnqueueInterjectionReq`, `SubmitDecisionReq`, `DecisionCard` |
| `internal/actor/node/actor.go` | sub-slice 2: raw-text persistence, MCP auto-answer block, decision fences, snapshot isolation |
| `internal/actor/run/types.go` | sub-slice 3: `CreatedBy`/`MCPLineageDepth`, `Source` on `SubmitTrapDecisionReq`, `RunClient.SubmitTrapDecision` |
| `internal/actor/run/run_actor.go` | sub-slice 3: persist + `summaryFromState` |
| `internal/actor/run/operator_actor.go` | sub-slice 3: `UpsertRun` inheritance |

## Helper Signatures

```go
// internal/session/diary.go
type CallerKind string

const (
    CallerKindHuman CallerKind = "human"
    CallerKindMCP   CallerKind = "mcp"
)

type CallerSource struct {
    Kind       CallerKind `json:"kind,omitempty"`
    ClientName string     `json:"client_name,omitempty"`
}

func (s CallerSource) EffectiveKind() CallerKind
func (s CallerSource) Normalize() CallerSource
func SanitizeClientName(raw string) string
func FormatInterjectionForLLM(item HumanInterjection) string

// internal/worker/runner/export_test.go (test-only)
func MergePendingInterjectionsForTest(entries []session.ConversationEntry, pending []session.HumanInterjection, nextSeq uint64) []session.ConversationEntry
```

## Data Flow

```
                NodeActor.EnqueueInterjection / control plane
                     │  req.Source.Normalize()
                     ▼
             HumanInterjection.Source  ──── FIFO drain ────┐
                     │                                     │
   ┌─────────────────┴──────────────────┐        ┌─────────┴──────────────────┐
   │ driveTurnLoop                      │        │ GateController.PreToolUse  │
   │  mergePreTurnInterjections         │        │  formatInterjectionsContext│
   │  ─ "## Latest [Human] Board Msgs"  │        │  ─ "[Human|Board] Interj." │
   │  ─ FormatInterjectionForLLM(item)  │        │  ─ FormatInterjectionForLLM│
   └─────────────────┬──────────────────┘        └─────────┬──────────────────┘
                     ▼                                     ▼
              sandboxed LLM prompt  (fence exists only here)

   ── worker restart before board write ──
   mergePendingInterjections(entries, pending, nextSeq)
        └─ synthesized ConversationEntry{ Text: raw, Source: item.Source.Normalize() }
                └─ later prompt assembly re-fences from Source
```

## Decisions

- **D1** `SanitizeClientName` scans bytes, not runes: non-ASCII is discarded wholesale, so a 64-byte
  cap can never split a UTF-8 sequence.
- **D2** `FormatInterjectionForLLM` is exported from `internal/session` so `gates.go` and `runner.go`
  share one fence and one trim rule; no duplicate format strings.
- **D3** Batch-level headers are computed before rendering (any-MCP ⇒ board header). A mixed batch
  therefore gets the neutral header, and every item still carries its own per-item fence/raw form.
- **D4** Persisted `Text`/`Message` is never XML-wrapped; the display channel and the prompt channel
  are separated at assembly time.
- **D5** `writeConversationEntry` changes only the heading, never the body, so US2 holds even for
  MCP entries.
- **D6** `mergePendingInterjections` normalizes on write, so `human` entries are explicit rather than
  relying on the empty-string fallback.

## Complexity Tracking

(none)
