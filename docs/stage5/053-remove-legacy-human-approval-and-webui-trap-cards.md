# 分片 053：彻底移除 `human_approval` 字段并升级 CLI 与 Vue 3 看板适配 `trap` 决策卡片

## 1. 目标与边界

1. 从 `worker`（含 `dynamic_worker` 的 `DecodeWorkerObject`）、`merge`、`.sofaplan` 计划导出、`applyeval`、`WorkerRunner` 与 `NodeActor` 中**彻底删除 `human_approval` 字段及相关旧代码路径**（含 `DecisionKindHumanApproval`、`PendingPublication` 旧审批分支与 `worker.fallback` 的 `"human_returned_upstream"` 旧触发器；所有人工审批与跨节点退回统一由 `after = [trap.human.<name>]` 承载）。
2. 升级 CLI（`internal/cli/apply_cmd.go`）交互式决策终端提示与 Vue 3 看板（`web/src/components/DecisionCardItem.vue`、`NodeInspectorDrawer.vue`），完整支持渲染并提交 `DecisionKindTrapHuman`（动态多选项按钮 + `require_feedback` 必填校验 + 绑定产物安全预览）与 `DecisionKindTrapPRClosed`（PR 未合并关闭的人工干预卡片），并重新构建内嵌静态资源 `internal/webui/dist/`。
3. 同步更新全仓受影响单测/集成测试、`docs/hcl-contract.md`、`docs/architecture-contract.md` 与 `examples/copilot-agy-self-host/`。

**前置依赖**：`051`, `052`。

---

## 2. 涉及包与文件清单

- `internal/worker/spec/{schema.go,object_decode.go,fallback.go,worker_test.go}`
- `internal/merge/spec/{schema.go,schema_test.go}`
- `internal/planner/{export.go,export_test.go}`
- `internal/applyeval/{eval.go,eval_test.go}`
- `internal/worker/runner/{worker_runner.go,runner_test.go}`
- `internal/actor/node/{types.go,actor.go,node_test.go}`
- `internal/cli/{apply_cmd.go,cli_apply_test.go}`
- `web/src/{api/types.ts,components/DecisionCardItem.vue,components/NodeInspectorDrawer.vue}` 及对应 `*.spec.ts`
- `internal/webui/dist/`（通过 `go run ./scripts/build-webui.go` 重新生成）
- `docs/{hcl-contract.md,architecture-contract.md}`、`examples/copilot-agy-self-host/{main.sofa.hcl,variables.sofa.hcl,copilot.auto.sofavars}`

---

## 3. 实现细则与防坑约束

1. **零残留清理旧 `human_approval`（后端）**：
   - 在 `worker`、Worker 对象元素与 `merge` 中移除 `"human_approval"` 属性白名单：任何 `.sofa.hcl` 继续写 `human_approval = ...` 均在 Plan 期立即报 `unsupported argument "human_approval"`；
   - 保留会话内 Agent 主动发起的 `DecisionKindRequestDecision`（`sofa_request_decision`）与 `DecisionKindPauseForHuman`（`sofa_pause_for_human`）完全不变；仅移除节点级旧版 `DecisionKindHumanApproval` 与 `SavePendingPublication` / `GetApproval` 冗余链路（因 `after = [trap.human.*]` 已在 `RunActor` 向后游暴露 `SUCCEEDED` 之前拦截，语义更强且无重复状态）。
2. **CLI 与 Vue 3 看板多选项及干预卡片体验**：
   - **安全红线保持不变**：预览 `trap "human"` 绑定的 HTML/目录类 `artifacts` 时，必须继续严格复用不带 `allow-same-origin` 的 `<iframe sandbox="allow-scripts" referrerpolicy="no-referrer">`（`ArtifactSandboxPreview.vue`），非 HTML 文本产物（如 `summary.md`）走纯文本安全预览；
   - **`DecisionKindTrapHuman` 渲染**：按 `trap_options: [{ id, label, require_feedback }]` 渲染选项按钮组；当用户选中 `require_feedback == true` 的选项（如“打回重改”）且反馈输入框为空时，前端禁用提交按钮并内联提示必填原因，后端同步兜底校验；
   - **`DecisionKindTrapPRClosed` 渲染**：醒目展示被关闭的 PR 编号/链接，提供「打回当前 Worker 继续修改」与「放弃并终止本次 Run」两个明确操作按钮及可选备注框；
   - `NodeInspectorDrawer.vue` 同步展示当前节点的 `after_steps` 进度条（各步名称、`PENDING / RUNNING / ARMED / WAITING_HUMAN / SUCCEEDED` 状态及当前轮询/等待摘要）。

---

## 4. 必测 TDD Red → Green 用例清单

- **Go 单元与契约测试**：
  - `worker` 或 `merge` 声明 `human_approval`、`fallback` 声明 `"human_returned_upstream"` 均在 Plan 期报错；
  - 原 `TestNodeActor_HumanApprovalVersionBindingAndAutoInvalidation` 等审批绑定测试完整迁移为 `trap "human"`（含 `bind_sha` + `artifacts`）等价用例并通过；
  - `cli_apply_test.go` 覆盖终端交互选择 `trap "human"` 选项、必填反馈拦截与 `PR Closed` 干预响应。
- **前端 Vitest 测试与构建校验**：
  - `npm --prefix web run typecheck` 与 `npm --prefix web test -- --run` 覆盖 `DecisionKindTrapHuman`、`require_feedback` 禁用态、`DecisionKindTrapPRClosed` 与 `after_steps` 面板；
  - 执行 `go run ./scripts/build-webui.go` 确保提交的 `internal/webui/dist/` 与源码完全一致。
