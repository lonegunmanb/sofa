# Data model — Slice 053a

## Removed Go fields / types

| Symbol | Kind | File | Replacement |
| :--- | :--- | :--- | :--- |
| `workerspec.Config.HumanApproval` | field | `internal/worker/spec/schema.go` | none — `trap "human"` via `after` |
| `"human_approval"` (worker whitelist) | map key | `internal/worker/spec/schema.go` | rejected as unsupported argument |
| `"human_returned_upstream"` (fallback trigger) | map key | `internal/worker/spec/fallback.go` | `trap "human"` `rework "<id>" { on = "<option>" }` |
| `mergespec.Config.HumanApproval` | field | `internal/merge/spec/schema.go` | none |
| `"human_approval"` (merge whitelist) | map key | `internal/merge/spec/schema.go` | rejected as unsupported argument |
| `"human_approval"` (worker export key) | map key | `internal/planner/export.go` | none |
| `"human_approval"` (merge export key) | map key | `internal/planner/export.go` | none |
| `applyeval.MaterializedMerge.HumanApproval` | field | `internal/applyeval/eval.go` | none |
| `runner.ApprovalTarget` | type | `internal/worker/runner/types.go` | `node.RaiseTrapDecisionReq` (already existed) |
| `runner.ApprovalRecord` | type | `internal/worker/runner/types.go` | none |
| `runner.PendingPublication` | type | `internal/worker/runner/types.go` | none — publication is pure |
| `runner.NodeOutcome.PendingApproval` | field | `internal/worker/runner/types.go` | `session.DecisionRequest` / trap cards |
| `runner.NodeControlPlane.{SavePendingPublication,LoadPendingPublication,GetApproval}` | methods | `internal/worker/runner/types.go`, `internal/actor/node/control_plane_client.go` | none |
| `runner.LocalNodeControlPlane.{SetApproval,ClearApproval}` | methods | `internal/worker/runner/types.go` | none |
| `node.DecisionKindHumanApproval` | const | `internal/actor/node/types.go` | `node.DecisionKindTrapHuman` |
| `node.DecisionCard.{Approved,ReturnedUpstream,ReturnFallback}` | fields | `internal/actor/node/types.go` | `SelectedOption`, `AnswerText`, `TrapOptions` |
| `node.SubmitDecisionReq.{Approved,ReturnedUpstream,ReturnFallback,CommitSHA,ArtifactIDs}` | fields | `internal/actor/node/types.go` | `SelectedOption`, `AnswerText` |
| `node.GetNodeStateResp.{PendingPublication,Approval}` | fields | `internal/actor/node/types.go` | none |
| `node.SavePendingPublicationReq`, `LoadPendingPublicationReq`, `LoadPendingPublicationResp`, `GetApprovalReq`, `GetApprovalResp` | types | `internal/actor/node/types.go` | none |
| `node.NodeActor.{SavePendingPublication,LoadPendingPublication,GetApproval}` | methods | `internal/actor/node/actor.go` | none |
| `server.NodeDetailResponse.{PendingPublication,Approval}` | fields | `internal/server/handlers.go` | `DecisionCards` |

## Retained decision model (must not change)

| Kind | Card fields | Submit payload | Invariants |
| :--- | :--- | :--- | :--- |
| `request_decision` | `Question`, `Options`, `Recommended`, `Context` | `selected_option` and/or `answer_text` | One of the two is required; appends interjection; auto-resumes unless run/node paused |
| `pause_for_human` | `PauseReason`, `Context` | `selected_option` and/or `answer_text` | Same as above |
| `trap_human` | `TrapType`, `TrapName`, `TrapOptions[]{ID,Label,RequireFeedback}`, `CommitSHA`, `ArtifactIDs`, `Artifacts`, `Question`, `Context` | `selected_option` (must be a declared option id), `answer_text` (required iff `require_feedback`) | Never bumps epoch, never claims a slot, never re-runs the worker; raises a `TrapAnswer` event for the RunActor `after` chain |
| `trap_pr_closed` | `TrapType="github_pr"`, `TrapName`, `Options=[continue_rework, abort_run]`, `CommitSHA`, `Context` | `selected_option` ∈ {`continue_rework`,`abort_run`} | Owned by `RunActor`; `continue_rework` bypasses `max_reworks`, `abort_run` fails the run cleanly |

## `.sofaplan` compatibility

Archived worker/merge config objects may still carry `human_approval`; the decoder simply
stops reading the key, so `LoadArchive` + `applyeval` continue to work. New exports never
emit the key.
