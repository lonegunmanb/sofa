# Feature Specification — Slice 048f: Plan-time `after` predecessor validation and `docs/hcl-contract.md` completion

**Feature directory**: `specs/048f-after-predecessor-validation-and-hcl-contract/`
**Status**: Implemented by this slice
**Blueprint**: `docs/stage5/048-two-label-addressing-and-action-schema.md` §3 item 3 and §4
**Predecessors**: `specs/048a-action-spec-registry-and-decoding/`,
`specs/048b-action-tool-and-sandbox-defaults/`, `specs/048c-applyeval-three-segment-addressing/`,
`specs/048d-actor-three-segment-refs-and-preflight/`,
`specs/048e-worker-and-merge-after-schema/`
**Follow-ups**: `049` (action runtime), `050` (`after` chain execution and runtime caller injection)

## 1. Problem

Slice 048e made `after = [...]` an accepted, shape-validated optional attribute on `worker`,
on every `dynamic_worker` `workers` element and on `merge`. It deliberately validated **shape
only**: a list/tuple whose known elements are `kind == "action"` block references.

Two rules from the Blueprint are still missing, and without them an invalid workflow plans
successfully and only fails at runtime (or silently reads an action output that never existed):

1. **Same-chain predecessor ordering.** `after[i]` may read the published output of an action only
   when that action appears earlier in the same `after` list. Today
   `after = [action.tool.notify, action.github_pr.open]` plans even though `notify` reads
   `action.github_pr.open.pr_url`, so the runtime chain would evaluate `notify` before the PR
   exists.
2. **No action runtime-output reads outside `after`.** A `worker.prompt`, `merge.target_branch`,
   `output`, `local`, or a `dynamic_worker` element member may not read
   `action.<type>.<name>.<attr>` at all. Only the bare block reference
   `action.<type>.<name>` passed **inside** an `after` list is legal.

The frozen `docs/hcl-contract.md` also still ends at `#### 5) merge` and does not document the
`action` block family or the `after` contract. The Blueprint assigns both the validator and the
frozen contract documentation to this final 048 slice (there is no separate `048g`).

## 2. Scope

### In scope

1. **R1 — same-chain predecessor ordering** in `internal/planner`, for every statically visible
   `after` list of a `worker` / `merge` block and of every `dynamic_worker` `workers` element:
   - for element index `i`, resolve the referenced action block `action.<type>.<name>` from the raw
     element traversal;
   - scan that action block's own expressions (outer attributes including `for_each`/`depends_on`/
     `precondition`, plus nested `config {}`/`retry {}`);
   - every `action.<x>.<y>(.<attr>...)` traversal inside it is a read of `action.<x>.<y>`, which
     MUST be present in the same `after` list at a position `< i`; a self reference at `== i` and
     a missing/forward reference are rejected with the frozen diagnostics.
2. **R2 — no action runtime-output reads outside `after`** in any non-`action` block of the module:
   `worker.prompt`/`system_prompt`, `merge.target_branch`, `output`/`local`/`variable`, nested
   `qc.criteria`, `dynamic_worker` element members other than `after`, etc. A traversal shaped
   `action.<type>.<name>[<index>].<attr>` (root `action`, attribute at steps 1 and 2, then an
   attribute or an index followed by an attribute) is rejected with the frozen diagnostic. Bare
   three-segment block references inside `after` are never rejected.
3. Hook both rules into `SofaConfig.Init`, per module, before `golden.InitConfig` so raw
   `hclsyntax` expressions are still available (the exported plan does not carry them).
4. Append the missing `action` block section and the `after` contract section to
   `docs/hcl-contract.md` (Chinese, matching the existing style).

### Explicitly out of scope (do NOT implement in this slice)

- Runtime chain execution, serial ordering, caller injection, `AfterChain` state machine (050).
- Re-validating `after` shape or kind (048e already emits
  `worker "w" after element 0 must reference an action block`).
- `trap` / `on_failure` (Stage 8).
- Plan-time validation of an `action` block's own `config {}` reads when that action is **not**
  listed in any `after` chain. This is a documented static-analysis gap closed by 050's runtime
  caller injection: such an action still plans (049 owns its runtime semantics).
- Any `golden` DAG/edge/label re-implementation, any decode/schema/export change, any change to
  `internal/plan`, `internal/applyeval`, `internal/actor`, `docs/stage5/048`, or `specs/048a`–`048e`.

## 3. Acceptance scenarios (from `docs/stage5/048` §3 item 3 and §4)

> 若 `after[i]` 的配置表达式引用了某个 `action.<t>.<n>` 的输出属性，则 `action.<t>.<n>` **必须出现在同一 `after` 列表的 `0 .. i-1` 位置**；
> 若引用了未出现在前序位置的 `action`（或在非 `after` 的普通节点中直接读取某个 `action` 的运行期输出），在 Plan 期立即报错指明缺失的前序动作。

Expanded for this slice:

- Ordered chain reading an earlier action output plans successfully for `worker`, `merge` and a
  `dynamic_worker` element; the exported `after` order is preserved.
- A transitive chain (`i` reads `i-1`, `i-1` reads `i-2`) plans successfully.
- A conditional `after` expression is validated branch-by-branch: a read is satisfied when its
  predecessor is earlier **within the same branch**.
- `after = [action.tool.notify, action.github_pr.open]` where `notify` reads `open.pr_url` fails
  with `... after element 0 (action.tool.notify) reads action.github_pr.open output, but
  action.github_pr.open is declared later at position 1; action.github_pr.open must appear before
  position 0`.
- `after = [action.tool.notify]` where `notify` reads `open.pr_url` fails with
  `... not listed in the same after list; add ... before position 0`.
- `after = [action.tool.notify]` where `notify` reads its own output fails with
  `... reads its own action.tool.notify output`.
- `worker.prompt = "see ${action.github_pr.open.pr_url}"`, `merge.target_branch =
  action.github_pr.open.pr_url`, and a `dynamic_worker` element `prompt = ...` fail with
  `... reads action.github_pr.open output outside after ...`.
- A computed `after` list (`[for ... : ...]`, function call, `local`/module output) is skipped at
  Plan time: no false positive, validation is deferred to runtime enforcement.
- A `worker` with an `after` chain plus unrelated nested blocks (`qc`) still plans.

## 4. User stories

### US1 — Ordered after-chains are validated at Plan time

**As** a workflow author **I want** the planner to reject an `after` chain whose step reads an
action that is not earlier in the same chain **so that** a chain can never depend on a step that
has not executed yet.

**Acceptance**
- Forward reads, missing predecessors and self references fail with element-indexed diagnostics.
- Ordered and transitive chains plan successfully for `worker`, `merge`, and `dynamic_worker`
  elements.
- Conditional lists are validated per branch; non-static list shapes are deferred.
- Diagnostics are deterministic (stable block order and sorted attribute traversal).

### US2 — Action runtime outputs are only readable inside an ordered after-chain

**As** a workflow author **I want** the planner to reject `action.<type>.<name>.<attr>` reads in
ordinary node attributes **so that** no expression can consume an action result that the runtime
never injects into that scope.

**Acceptance**
- `worker.prompt`, `merge` attributes, `dynamic_worker` element members, `output`/`local`, and
  nested blocks are all covered recursively.
- Bare `action.<type>.<name>` block references inside `after` are never rejected.
- The diagnostic names the offending attribute path and the referenced action.

### US3 — Frozen HCL contract documents the action block and the after contract

**As** a workflow author **I want** `docs/hcl-contract.md` to describe `action "<type>" "<name>"`
and the `after` ordering rules **so that** the frozen skeleton contract matches the planner.

**Acceptance**
- New sections `#### 6) action` and `#### 7) after` are appended after `#### 5) merge`.
- Existing sections are unchanged except for one-line cross references.
- The documented diagnostics match the frozen templates and the 048a/048e contracts.

## 5. Success criteria

- R1 and R2 reject the exact invalid HCL scenarios above and accept every valid scenario.
- No `golden` capability is re-implemented; no decode, schema or export change.
- `gofmt -l .`, `go vet ./...`, `go test ./internal/planner/ -count=1` (including all 048a–048e
  tests) and `go test ./... -count=1` pass.
- `docs/hcl-contract.md` gains the two documented sections with verbatim diagnostics.
