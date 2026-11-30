# 阶段八（Stage 8）开发总纲：零容器轮询 `trap` 门禁、`rework` 打回路由与移除 `human_approval`

> **面向开发与 QC Agent 的强制阅读说明**：
> 阶段八包含 **3 个按序递进的单职责微切片（`051`–`053`）**，所有设计分支已通过 `/grill-me` 冻结。在为任一切片执行 `/speckit-specify`、`/speckit-plan`、`/speckit-tasks` 或编写代码之前，**必须完整阅读本总纲及对应编号的分片蓝图**，严格按文档给定的包路径、接口签名、安全不变量与 Red → Green TDD 用例落地，**严禁自行发明替代架构、引入公网 Webhook 入口或保留旧 `human_approval` 兼容层**。

---

## 1. `/grill-me` 冻结的 6 条核心设计契约

1. **平铺双标签声明式 `trap "<type>" "<name>"`（不套 `config {}`、不设 `enabled`）**：
   - 复用 `048` 打通的三段式双标签块机制（`BlockType() == "trap"`、`Type() == "<type>"`、`AddressLength() == 3`，地址为 `trap.<type>.<name>`）；
   - **属性直接平铺书写**（不套 `config {}`），且不设 `enabled = bool` 冗余字段；与 `action` 一致，顶层声明 `trap` 不自行独立执行，仅在被 `worker` 或 `merge` 的 `after = [...]` 引用时按顺序挂载触发，作用域内同样支持 `caller` 与前序 `action.*` / `trap.*` 输出读取。
2. **零容器挂起与纯轮询驱动（默认 `poll_interval = "1m"`，无公网 Webhook）**：
   - `trap` 进入等待（`ARMED` / `WAITING_HUMAN`）期间**不占用任何容器或 `sofa-worker` 并发槽位**；
   - 外部状态探测型 `trap`（`github_pr`、`probe`）**一律不设公网 Webhook 接收端**，统一由持久化 Dapr Reminder 按 `poll_interval`（省略时默认 **`"1m"`**）驱动短探针轮询，确保单机 `sofa server --dev`（内网/NAT 后）与分布式集群拥有 100% 一致的零配置运行体验。
3. **受控打回重改（`rework`）与上下文无损衔接**：
   - 每个 `trap` 支持声明 0 个或多个 `rework "<name>" { on = [...], target = optional(...), max_reworks = optional(int, default 5) }`；
   - `target` 省略（或写 `target = caller`）时，直接调用当前宿主 `worker` 的 `NodeActor.AdvanceForRework`：保留当前分支与完整检查点历史，递增 `Epoch`，清空本轮 `AfterSteps` 游标，并将人工批注、PR Review 意见或 CI 失败摘要作为高优返工反馈注入新一轮会话；Agent 修复通过 QC 后重新从头执行 `after = [...]`（配合 `049` `github_pr` 自动更新同一 PR）；
   - `target` 显式指向正向祖先 `worker.<upstream>` 时，走 `RunActor` 跨节点级联重置与 `AdvanceForRework`。
4. **首批内置 4 种 `trap` 类型**：
   - **`trap "human"`**：看板/CLI 多路按钮裁决（声明 1 个或多个 `option "<id>" { label, require_feedback? }`，可选绑定 `bind_sha` 与 `artifacts`）；
   - **`trap "timer"`**：基于 Dapr Reminder 的持久化冷却等待（必填正时长 `duration`）；
   - **`trap "probe"`**：按 `poll_interval` 周期调用 `go_tool` / `external_tool` 探测任意外部系统（严格遵循与 `worker` / `action "tool"` 相同的 `0 / 1 / >=2` `sandbox` 规则）；
   - **`trap "github_pr"`**：轮询指定 GitHub PR 状态；当满足 `pass_on = ["merged"]` 时，对外暴露 `.merge_commit_sha` 并将宿主节点最终 `upstream` 自动推进至目标分支上的 `merge_commit_sha`。
5. **`trap "github_pr"` 的两项关键工程策略**：
   - **CI 失败结算策略（`checks_fail_fast` 默认 `false`）**：默认 `checks_fail_fast = false`，当检测到某项 Check 失败但同一 `head_sha` 上仍有其他 Check 处于排队/运行中时，继续等待本轮所有 Check 出完结果后将全部失败日志**一次性合并打包**打回给 `worker`；支持显式设置 `checks_fail_fast = true` 见红立即打回；
   - **PR 未合并被关闭（被拒绝）的人工干预兜底**：当轮询发现 PR 处于 `closed` 且 `merged == false`（且 `"closed"` 未被显式列入 `pass_on` / `rework.on`）时，不盲等超时也不直接把整条 Run 标败，而是自动进入 `WAITING_HUMAN` 弹出人工干预卡片，由人类选择 **「打回当前 worker 继续开发」** 或 **「放弃并终止本次 Run」**。
6. **彻底移除旧 `human_approval` 字段**：
   - 从 `worker`（含 `dynamic_worker` 元素对象）与 `merge` 中**彻底删除 `human_approval` 字段**及旧版专属分支，全仓审批体验统一收归 `after = [trap.human.<name>]`。

---

## 2. 阶段八微切片索引（`051`–`053`）

| 编号 | 设计文档 | 核心交付物 | 前置依赖 |
| :--- | :--- | :--- | :--- |
| **051** | [051-trap-schema-and-human-timer-traps.md](./051-trap-schema-and-human-timer-traps.md) | `trap` 平铺语法与 `rework` Plan 校验、`AfterChain` 零容器挂起与 `rework` 回跳闭环、`trap "human"` 与 `trap "timer"` 实现 | Stage 7（`048`–`050`） |
| **052** | [052-trap-polling-probe-and-github-pr.md](./052-trap-polling-probe-and-github-pr.md) | 默认 `1m` 持久化轮询调度、`trap "probe"` 沙箱探针、`trap "github_pr"`（含 `checks_fail_fast` 全量结算、未合并关闭人工干预卡片、合并后自动推进 `upstream`） | `051` |
| **053** | [053-remove-legacy-human-approval-and-webui-trap-cards.md](./053-remove-legacy-human-approval-and-webui-trap-cards.md) | 彻底移除 `worker` / `merge` 的 `human_approval` 字段、CLI 与 Vue 3 看板适配自定义多选项 `trap` 卡片与 PR 关闭干预卡片 | `051`, `052` |
