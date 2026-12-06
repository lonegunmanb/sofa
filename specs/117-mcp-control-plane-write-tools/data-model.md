# Data Model: Slice 117

## 1. MCP protocol layer (`internal/mcpserver`)

### ProtocolError

| Field | Type | Notes |
| --- | --- | --- |
| `Code` | `int64` | `-32024` or `-32025` |
| `Message` | `string` | redacted, actionable |
| `Data` | `map[string]any` | structured fields, marshalled into `json.RawMessage` |

### CallerIdentity

| Field | Type | Notes |
| --- | --- | --- |
| `ClientName` | `string` | handshake client name; normalized by the port |

### Write query/result types

| Type | Fields |
| --- | --- |
| `MintUploadQuery` | `Namespace`, `Caller` |
| `MintUploadResult` | `UploadURL`, `RunID`, `ExpiresAt` |
| `ForkRunQuery` | `RunID`, `Vars map[string]json.RawMessage`, `Caller` |
| `ForkRunResult` | `RunID`, `Namespace`, `Status`, `PlanSHA256` |
| `RunLifecycleQuery` | `RunID`, `Mode` (pause only) |
| `RunLifecycleResult` | `RunID`, `Status`, `Paused` |
| `RerunNodeQuery` | `RunID`, `NodeAddr` |
| `RerunNodeResult` | `RunID`, `NodeAddr`, `Status` |
| `DivergeNodeQuery` | `RunID`, `NodeAddr`, `OverrideMode`, `HCLOverride`, `BaseMode`, `Caller` |
| `DivergeNodeResult` | `RunID`, `ParentRunID`, `DivergedFromNode`, `BaseMode`, `Namespace`, `Status` |
| `BoardMessageQuery` | `RunID`, `NodeAddr`, `Message`, `WaitForConfirmation`, `Caller` |
| `BoardMessageResult` | `ID`, `Status`, `Epoch`, `AutoResumed` |
| `RespondDecisionQuery` | `RunID`, `CardID`, `NodeAddr`, `SelectedOption`, `AnswerText`, `Answers`, `Caller` |
| `DecisionResolutionView` | `RunID`, `NodeAddr`, `Target`, `Payload` |
| `VarWriteEntry` | `Name`, `Value json.RawMessage`, `Sensitive` |
| `UpsertVarsQuery` | `Scope`, `Namespace`, `Entries`, `Caller` |
| `DeleteVarQuery` | `Scope`, `Namespace`, `Name`, `Caller` |
| `VarsWriteResult` | `Scope`, `Namespace`, `Names []string` |

## 2. Server orchestration (`internal/server`)

### ForkRunInput

| Field | Type | Notes |
| --- | --- | --- |
| `RunID` | `string` | parent run |
| `Body` | `ForkRunRequest` | existing REST request |
| `Caller` | `session.CallerSource` | zero value for HTTP |
| `NextLineageDepth` | `uint32` | `0` for HTTP |
| `LockNamespace` | `bool` | MCP forces the parent namespace |
| `SkipPersist` | `bool` | MCP forces `persist_scope=""`, `new_custom=nil` |

### DivergeInput

| Field | Type | Notes |
| --- | --- | --- |
| `RunID`, `NodeAddr` | `string` | |
| `Body` | `run.DivergeRunRequest` | existing REST request |
| `Caller` | `session.CallerSource` | |
| `NextLineageDepth` | `uint32` | |

### apiError

| Field | Type | Notes |
| --- | --- | --- |
| `Status` | `int` | HTTP status for the REST handler |
| `Payload` | `any` | JSON body for the REST handler |
| `Cause` | `error` | typed sentinel for the MCP port |

## 3. Actor state additions (additive, zero value = human)

| Type | New field |
| --- | --- |
| `node.EnqueueInterjectionReq` | `Source session.CallerSource` |
| `node.SubmitDecisionReq` | `Source session.CallerSource` |
| `session.HumanInterjection` | `Source` (already present) |
| `session.ConversationEntry` | `Source` (already present) |
| `node.DecisionCard` | `Source` (already present) |
| `run.StartRunReq` | `CreatedBy`, `MCPLineageDepth` (already present) |

## 4. Persistence invariants

- `HumanInterjection.Source` and the mirrored `ConversationEntry.Source` are written from the same
  normalized request source, so the prompt fence and the timeline never disagree.
- `MCPLineageDepth` is monotonically `parent + 1` for MCP fork/diverge and `0` for a human HTTP fork.
- A variable write never mutates a name that is sensitive in either the `global` or the target
  `namespace` tier.
