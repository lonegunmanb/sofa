# Feature Specification — 053a Remove legacy `human_approval` (backend, CLI, examples, contracts)

## Purpose

Stage 5 `053` §3.1 removes the legacy worker/merge `human_approval` attribute and the old
node-level approval runtime, because human review is now expressed exclusively as
`after = [trap.human.<name>]` (`051` / `052`). Human gates therefore run **after** node success
as part of the `after` chain, owned by the `RunActor`, instead of blocking publication inside
`WorkerRunner`/`NodeActor`.

This slice (053a) delivers the **Go backend, CLI, examples and contract documentation**.
The dashboard/WebUI trap cards (`web/**`, `internal/webui/dist/**`,
`scripts/build-webui.go`) are out of scope and belong to `053b`.

## Problem statement

`human_approval` is a second, weaker human-review channel:

- it duplicates `trap "human"` (no options, no bound artifacts preview, no `require_feedback`);
- it forces `WorkerRunner` to persist a `PendingPublication` and block before `work_branch`
  publication, adding an epoch-fenced state machine that `051`/`052` already supersede;
- it can silently stall a run when an operator approves a stale `(commit_sha, artifact_ids)`
  pair, which the node-level "auto invalidation" only partially mitigates;
- CLI `sofa decisions respond --approve/--reject/--return-fallback --commit-sha --artifact-id`
  exposes that legacy channel and cannot drive multi-option `trap "human"` cards.

## User stories

### US1 — Stale `human_approval` fails at Plan with an actionable error

As an operator, I want any `.sofa.hcl` that still declares `human_approval` (static `worker`,
`merge`, or a `dynamic_worker` `workers = list(object({...}))` element) to fail at Plan time
with `unsupported argument "human_approval" ...`, so I never believe a human gate is armed
when it is not.

**Given** `worker "w" { ... human_approval = "required" }`
**When** the module is planned
**Then** decoding fails with `unsupported argument "human_approval" in worker block`.

**Given** `merge "m" { ... human_approval = "optional" }`
**When** the module is planned
**Then** decoding fails with `unsupported argument "human_approval" in merge block`.

**Given** a `dynamic_worker` whose `workers` list element declares `human_approval`
**When** the module is planned
**Then** object decoding fails with `unsupported argument "human_approval" in worker block`
(the object form is validated by the same worker decoder, never by a duplicated whitelist).

### US2 — `fallback` rejects the removed upstream trigger

As an operator, I want `fallback "x" { on = ["human_returned_upstream"] }` to be rejected
because returning work upstream is now a `trap "human"` `rework` option, not a fallback.

**Then** decoding fails with
`fallback "x" has invalid trigger "human_returned_upstream"`.

### US3 — Publication is gated by gatekeeper + QC + epoch fencing only

As a worker, I want my verified commit published immediately after gatekeeper/QC pass,
without a `human_approval` pause, so the `work_branch` is available to the `after` chain
(including `trap "human"` with `bind_sha` + `artifacts`).

**Given** a worker with no `after` chain and passing QC **When** `WorkerRunner` finishes
**Then** it returns `succeeded` with a pushed `work_branch` and never `waiting_human`.

### US4 — `sofa apply` renders trap-aware decision hints

As an operator, I want the CLI to render, for each pending card kind:

- `trap_human`: prompt/context, trap type+name, bound commit SHA, bound artifact count/IDs,
  each option `- <id>: <label>` with `[feedback required]`, and the exact
  `sofa decisions respond <card-id> --choice <option-id> [--comment "..."]` hint;
- `trap_pr_closed`: closed-PR context plus the two choices `continue_rework` / `abort_run`;
- `request_decision` / `pause_for_human`: unchanged generic hint.

`sofa apply` MUST NOT block on stdin (CI hang risk).

### US5 — `sofa decisions respond` enforces trap options client-side

As an operator, I want `decisions respond` to:

- accept only `--choice`, `--comment`, `--run`, `--node` (legacy approval flags removed);
- submit only `selected_option` / `answer_text`;
- for a resolvable `trap_human` card, require `--choice`, reject unknown option IDs listing
  the valid IDs, and reject `require_feedback` options with a blank `--comment` as a
  client-side usage error (no request sent, stderr mentions feedback);
- for a resolvable `trap_pr_closed` card, require `--choice` ∈ {`continue_rework`,`abort_run`};
- keep the current permissive behavior for `request_decision` / `pause_for_human`;
- defer to the server (authoritative) when the card cannot be resolved.

`decisions list` shows card kind, trap type/name, bound commit/artifact count and option IDs.

### US6 — Archived `.sofaplan` files still load

As an operator recovering an in-flight run, I want an archived plan that still contains
`human_approval` to load without error (the attribute is simply ignored), so a stale archive
never blocks recovery.

## Deterministic invariants

1. No Go identifier, JSON field, HCL whitelist entry, `.sofaplan` export key, REST body field
   or CLI flag named `human_approval` / `HumanApproval` / `human_returned_upstream` /
   `PendingPublication` / `ApprovalRecord` / `DecisionKindHumanApproval` remains in
   production code.
2. `DecisionKindRequestDecision`, `DecisionKindPauseForHuman`, `DecisionKindTrapHuman` and
   `DecisionKindTrapPRClosed` keep their exact strings and semantics.
3. `trap "human"` cards keep `TrapType`, `TrapName`, `CommitSHA`, `Artifacts`, `ArtifactIDs`,
   `TrapOptions`, and `require_feedback` server-side enforcement.
4. `NodeControlPlane` keeps epoch fencing, QC ledger snapshot, interjection and work-branch
   registration methods only.
5. Publication ordering stays: verified checkpoint → artifact validation/publish →
   squash → `RegisterWorkBranch` → idempotent push → `succeeded`.

## Scope boundary (hard)

In scope:

- `internal/worker/spec/{schema.go,fallback.go,worker_test.go,dynamic_test.go,fallback_test.go}`
- `internal/merge/spec/{schema.go,schema_test.go}`
- `internal/planner/{export.go,export_test.go}`
- `internal/applyeval/{eval.go,export_test.go}`
- `internal/worker/runner/{types.go,worker_runner.go,runner_test.go,runner_integration_test.go,runner_log_metadata_test.go,qc_negotiation_test.go,qc_settings_parity_test.go,agy_plugin_integration_test.go,copilot_plugin_integration_test.go}`
- `internal/actor/node/{types.go,actor.go,control_plane_client.go,node_test.go,node_integration_test.go,session_summary_test.go}`
- `internal/server/{handlers.go,server_test.go}`
- `internal/cli/{apply_cmd.go,ops_cmd.go,cli_apply_test.go}`
- `examples/**`, `docs/hcl-contract.md`, `docs/architecture-contract.md`, `README.md`,
  `readme-en.md`, `specs/053a-remove-legacy-human-approval-and-cli/`

Out of scope — MUST NOT be edited:

- `web/**`, `internal/webui/dist/**`, `scripts/build-webui.go` (053b; no Node/npm here).
- `internal/trap/**` (frozen contract) and `internal/actor/run/**` (trap runtime already
  implements `trap_human` / `trap_pr_closed`).
- `docs/stage1..stage6/**` and historical `specs/0xx-*`.
- Any new dependency; any `golden` capability re-implementation; any custom check that
  duplicates schema/whitelist validation.

## Acceptance criteria

- AC1 `human_approval` in a static `worker` block → exact Plan error
  `unsupported argument "human_approval" in worker block`.
- AC2 `human_approval` in a `merge` block → `unsupported argument "human_approval" in merge block`.
- AC3 `human_approval` in a `workers = list(object({...}))` element → worker-object error.
- AC4 `fallback { on = ["human_returned_upstream"] }` → exact invalid-trigger error.
- AC5 Exported (and re-decoded) worker/merge plan configs have no `human_approval` attribute.
- AC6 A legacy `.sofaplan` worker object containing `human_approval = "required"` decodes
  without error and the field is absent from the resulting config.
- AC7 `WorkerRunner` publishes on a single pass with no human gate and no
  `human_returned_upstream` fallback.
- AC8 `NodeActor` raises a `trap "human"` card with options/commit/artifacts, enforces
  `require_feedback`, and invalidates a stale card after a later terminal outcome.
- AC9 CLI apply hint renders prompt, option IDs and `[feedback required]` for `trap_human`,
  and both choices for `trap_pr_closed`.
- AC10 `decisions respond --choice approve --comment ...` posts only
  `run_id`/`node_addr`/`selected_option`/`answer_text`.
- AC11 `require_feedback` + blank comment → non-zero exit, no HTTP request, stderr mentions
  feedback.
- AC12 `trap_pr_closed` accepts both choices and rejects an invalid one client-side.
- AC13 `--approve` / `--commit-sha` are unknown flags.
- AC14 `gofmt -l .` empty, `go vet ./...` clean, `go test ./... -count=1` green, and both
  residue greps in `contracts/legacy-removal-and-cli-decisions.md` return zero hits outside
  historical docs/specs.

## Non-goals

- WebUI trap cards, artifact sandbox previews, `after_steps` progress rendering (053b).
- Any change to `trap` schema/runtime semantics.
- Removing `request_decision` / `pause_for_human` decision kinds.
