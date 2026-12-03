# Frozen Contract — Active Documentation Closure

Feature: `055-self-host-pr-pipeline-and-contract-closure`

## 1. Scope

Editable (active) documents:

- `docs/hcl-contract.md`
- `docs/architecture-contract.md`
- `README.md`
- `readme-en.md`

Non-editable (historical archives, MUST NOT be touched):

- `docs/stage1/**` … `docs/stage5/**`
- `specs/001-*` … `specs/044-*`
- `examples/copilot-self-host/**` (legitimately keeps `dynamic_worker`)

## 2. Ban list

The following literal tokens MUST NOT appear in any active document:

| Banned token | Why |
|--------------|-----|
| `based_source` | Legacy upstream attribute, removed with **no** compatibility alias; `upstream` is the sole declaration. |
| `human_approval` | Legacy implicit human-approval attribute; replaced by explicit `trap "human"` + `after`. |
| `dynamic "worker"` | Legacy escaped-heredoc `dynamic "worker"` form; replaced by first-class `dynamic_worker "name"` and `serialized_worker "name"` blocks. |
| `serial = bool` | Legacy boolean `serial` attribute on `dynamic_worker`; replaced by the `serialized_worker` block type. |

Verification (must print nothing):

```bash
grep -rn 'based_source\|human_approval\|dynamic "worker"\|serial = bool' \
  docs/hcl-contract.md docs/architecture-contract.md README.md readme-en.md
```

## 3. Rewrite rules for `docs/hcl-contract.md`

Six legacy mentions are rewritten. Each rule preserves the surrounding contract
meaning and keeps every stable error text that does not name legacy syntax.

| Line (pre-edit) | Current text (excerpt) | Rewrite |
|---|---|---|
| 18 | `旧属性 based_source 已移除，写入即报 unsupported argument "based_source"（不提供任何兼容别名）。` | Delete the sentence. The preceding sentence already states `upstream` is the sole upstream declaration. |
| 329 | `unsupported argument "based_source" in worker block`（旧属性无兼容别名）、 | Remove the whole item including its trailing `、` from the fixed-error list. Remaining items keep their punctuation. |
| 345 | removed-syntax list containing `dynamic "worker"` | Remove only the `dynamic "worker"` item. Keep `serial`, `iterator`, `content`, `content_template`, `for_each`. |
| 350 | `<scope> no longer supports dynamic "worker" blocks; ...` bullet | Delete the whole bullet. |
| 415 | `serialized_worker no longer supports dynamic "worker" blocks; ...` bullet | Delete the whole bullet. |
| 446 | merge `upstream` paragraph containing `、unsupported argument "based_source" in merge block` | Remove that clause; keep the rest of the paragraph. |

## 4. Rewrite rules for `README.md` / `readme-en.md`

The self-host (`examples/copilot-agy-self-host`) sections must describe the current
pipeline:

- Plan stage produces an **ordered slice plan** (`Slices []SlicePlan`, i.e.
  `{"slices": [{"name": ..., "prompt": ...}]}`) via `go_tool "submit_slice_plan"`.
- Implementation runs through `serialized_worker "implement_slices"` (NOT
  `dynamic_worker`), one slice at a time, each starting from the previous slice's commit.
- The four boolean toggles and both delivery modes (local chaining vs. per-slice GitHub
  PR delivery) are documented with their `false` defaults.
- Outputs are `final_commit_sha` and `final_branch`.
- No `worker "implement_slice"`, no `dynamic_worker`, no `merge "integrate"` references.
- Install/plan/apply commands are preserved verbatim.

`docs/architecture-contract.md` must be audited and any legacy token removed; if no
token is present, the file is unchanged.

### 4.1 Toggle-name collision rule

One of the four shipped boolean variables contains the banned substring `human_approval`.
The ban targets the legacy *worker attribute*, so it is kept literal; the variable itself
is **not** renamed (its name is frozen by `contracts/self-host-pipeline.md`, and the code,
`variables.sofa.hcl`, and tests all use it).

Therefore the active documents refer to that toggle descriptively ("planning-approval
toggle" / 「规划审批」) and point at `examples/copilot-agy-self-host/variables.sofa.hcl`
for its exact declaration instead of spelling the identifier. The other three toggles
(`review_before_pr`, `enable_pr_delivery`, `review_pr`) are named verbatim because they do
not collide. This keeps both requirements true at once: the verification grep in §2 prints
nothing, and no code/contract identifier changes.

## 5. Stability requirement

Rewrites are documentation-only. They MUST NOT change any HCL schema, diagnostic code,
or runtime behavior. The stable error texts that remain untouched after the rewrite are
considered part of the contract and must be preserved verbatim.
