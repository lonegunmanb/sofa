# Data Model — QC Severity and Review Ledger

## QCIssueInput

| Field | Type | Constraint |
| --- | --- | --- |
| `Criterion` | string | must exist in configured criteria |
| `Code` | string | non-empty |
| `Message` | string | non-empty |
| `Path` | string | optional |
| `Evidence` | string | optional |
| `RepairHint` | string | optional |
| `Severity` | string | omitted -> `blocker`; enum `blocker`, `suggestion` |

The complete input slice is validated before any ID or sequence mutation.

## QCIssue

| Field | Type | Constraint |
| --- | --- | --- |
| `ID` | string | host-assigned `QC-NNN` |
| `Criterion` | string | configured criterion key |
| `Code` | string | non-empty |
| `Message` | string | non-empty |
| `Path` | string | optional |
| `Evidence` | string | optional |
| `RepairHint` | string | optional |
| `Resolved` | bool | resolution status |
| `ResolutionEvidence` | string | required when resolved |
| `Severity` | string | enum `blocker`, `suggestion` |
| `OpenedRound` | integer | current QC round; zero may be omitted in JSON |
| `NegotiationHistory` | list | ordered `QCNegotiationEntry` values |

## QCNegotiationEntry

| Field | Type | Constraint |
| --- | --- | --- |
| `Round` | integer | QC round associated with the exchange |
| `Actor` | string | semantic actor, normally `worker` or `qc` |
| `Action` | string | semantic action such as `accept`, `dispute`, `uphold`, `withdraw`, `downgrade` |
| `Rationale` | string | required audit rationale |

## QCLedger

| Field | Type | Constraint |
| --- | --- | --- |
| `criteria` | map | non-empty configured criteria |
| `nextSeq` | integer | monotonic start at 1 |
| `currentRound` | integer | assigned to newly opened issues |
| `history` | list | all issues in deterministic order |
| `byID` | map | unique issue index |
| `openIDs` | list | unresolved issues in open order |

## QCConfig

| Field | Type | Constraint |
| --- | --- | --- |
| `MaxQCNegotiationRounds` | integer | default `10`; must be `>= 0` |

## Persistence Compatibility

- Legacy `QCIssue.Severity == ""` restores as `blocker`.
- Invalid non-empty restored severities reject the entire snapshot.
- Missing or null `max_qc_negotiation_rounds` decodes as `10`.
- Archive export emits `max_qc_negotiation_rounds` as a number.
