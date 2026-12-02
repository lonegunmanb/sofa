# Data Model: QC Negotiation

## Negotiation Config

| Field | Type | Constraints |
| --- | --- | --- |
| `max_qc_negotiation_rounds` | integer | decoded default `10`; `0` disables; `< 0` invalid |
| `MaxProtocolAttempts` | integer | positive safety bound; exhaustion fails the node |
| `lastWorkSessionID` | string | resume ID for Worker negotiation |
| `lastQCSessionID` | string | resume ID for QC adjudication |

## Worker Decision

| Field | Type | Constraints |
| --- | --- | --- |
| `issue_id` | string | exactly one pending open blocker; no duplicates |
| `action` | enum | `accept` or `dispute` |
| `rationale` | string | trimmed value must be non-empty |

## QC Ruling

| Field | Type | Constraints |
| --- | --- | --- |
| `issue_id` | string | exactly one disputed blocker; no duplicates or outside IDs |
| `ruling` | enum | `withdraw`, `downgrade`, or `uphold` |
| `rationale` | string | trimmed value must be non-empty |

## Negotiation Turn State

| Field | Type | Constraints |
| --- | --- | --- |
| `Round` | integer | positive, 1-based negotiation round |
| `AcceptedIDs` | string list | Worker-only, copied from accepted decisions |
| `DisputedIDs` | string list | Worker disputes sent to QC |
| `UpheldIDs` | string list | QC rulings that remain blockers for the next round |
| `TurnDone` | boolean | set only after complete valid ledger write |

## QC Ledger

`QCIssue` remains the canonical record for severity, open/resolved status,
`OpenedRound`, and `NegotiationHistory`. Entries use positive `Round`, actor `worker|qc`,
and actions `accept|dispute|withdraw|downgrade|uphold`.

## State Transitions

```text
revise
  -> Worker responds
  -> all accept: unlock Work, rework accepted blockers
  -> disputes: QC rules
       -> no upheld + no open blocker: direct publish
       -> no upheld + accepted blockers remain: Work rework
       -> upheld: next Worker round
       -> over budget: failed
max_qc_negotiation_rounds == 0
  -> direct Work rework
```
