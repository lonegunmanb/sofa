# 分片 051：`trap "<type>" "<name>"` 平铺语法、`rework` 回跳闭环与内置 `human` / `timer`

## 1. 目标与边界

1. 新建 `internal/trap/spec`，实现平铺属性结构的 `trap "<type>" "<name>"` 注册表（注册 `"human"`、`"timer"`、`"probe"`、`"github_pr"` 四类 `AddressLength() == 3` 双标签块）、嵌套 `option "<id>"` 与 `rework "<name>"` 块解码、以及 `after = [...]` 中混排 `action` 与 `trap` 的 Plan 期校验。
2. 扩展 `050` 的 `AfterChain` 状态机以支持 `trap` 步骤零容器挂起（`ARMED` / `WAITING_HUMAN`）、`pass_on` 正向放行、以及 `rework` 触发本实例 `caller` 返工或跨节点祖先级联返工（含 `max_reworks` 上限计数）。
3. 落地 `trap "human"`（多选项版本绑定决策卡片 + `require_feedback` 强校验）与 `trap "timer"`（Dapr Reminder 持久化冷却定时器）运行时执行闭环。

**前置依赖**：Stage 7（`048`–`050`）。

---

## 2. 涉及包与文件清单

- `internal/trap/spec/{registry.go,schema.go,human.go,timer.go,probe.go,github_pr.go,schema_test.go}`（新增）
- `internal/plan/{model.go,codec.go,display.go}`（`validNodeKinds` 新增 `"trap"`）
- `internal/planner/{config.go,defaults.go,worker_fallback.go,export.go,trap_test.go}`
- `internal/applyeval/{context.go,after.go,after_test.go}`
- `internal/actor/node/{types.go,actor.go,node_test.go}`
- `internal/actor/run/{types.go,run_actor.go,after_chain.go,run_actor_test.go}`
- `docs/hcl-contract.md`

---

## 3. 实现细则与防坑约束

1. **`trap` 平铺语法与静态校验约束（`internal/trap/spec`）**：
   - **严禁嵌套 `config {}` 块，严禁声明 `enabled` 属性**；所有类型共享可选 `timeout`（正 Go duration）与嵌套 `rework "<name>"` 块（`timer` 除外，`timer` 不声明 `pass_on` / `rework`）；
   - `rework "<name>"` 规则：
     - `on`（必填非空已知字符串列表，元素必须属于当前 `trap` 合法的结果枚举且不得与 `pass_on` 重叠）；
     - `target`（可选：省略或写 `caller` 表示打回触发该 `trap` 的当前 `worker`——注意若该 `trap` 被挂载在 `merge.after` 上而 `rework` 省略了 `target`，Plan 期必须报错要求显式指定上游 `target = worker.<name>`！显式指定 `worker.<name>` 时复用 `ValidateWorkerFallbackTargets` 校验其必须是宿主节点的正向 DAG 祖先）；
     - `max_reworks`（可选正整数，默认 `5`）。
   - **`trap "human"` 专属字段**：必填 `prompt`（字符串，可引用 `caller.*` 与前序 `action.*`），可选 `bind_sha`（字符串）与 `artifacts`（`artifact` 对象列表），必填至少 1 个 `option "<id>" { label = string, require_feedback = optional(bool, false) }`，必填非空 `pass_on`（所有条目及 `rework.on` 条目必须在已声明的 `option` ID 集合内）；公开 `Value()`：`{ address, kind = "trap", type = "human", name, outcome = string, feedback = string }`。
   - **`trap "timer"` 专属字段**：必填 `duration`（正 Go duration，如 `"10m"`）；公开 `Value()`：`{ address, kind = "trap", type = "timer", name, completed_at = string }`。
   - **`trap "probe"` 与 `trap "github_pr"` Schema 预注册**：在本切片一并完成静态字段校验与 `applyModuleDefaults` 对 `trap "probe"` 的 `0 / 1 / >=2` `sandbox` 默认推导，运行期执行器由分片 `052` 实现。
2. **零槽位挂起与 `rework` 路由状态机（`internal/actor/run/after_chain.go`）**：
   - 当 `AfterChain` 推进至 `trap "timer"` 时：记录持久化 `DeadlineAt = now + duration` 并注册按步命名的 Dapr Reminder，立即释放 Actor 锁（零容器、零 `sofa-worker` 槽位）；Reminder 到期（或服务重启对账发现 `now >= DeadlineAt`）时自动将该步置为 `SUCCEEDED` 并推进 `after[i+1]`。
   - 当推进至 `trap "human"` 时：在宿主 `NodeActor`（若宿主为 `merge` 则在 `RunActor` 决策表）生成 `DecisionKindTrapHuman` 卡片（携带 `Options: []TrapOption{ID, Label, RequireFeedback}`、绑定的 `CommitSHA` 与 `Artifacts`），将步骤与 Run 状态置为 `WAITING_HUMAN`：
     - 提交回答时，若所选 `option.RequireFeedback == true` 且 `AnswerText` 为空白，返回 `400 INVALID_INPUT` 拒绝提交；
     - 命中 `pass_on`：记录 `{ outcome, feedback }` 输出，推进下一步；
     - 命中 `rework`：累加持久化 `(HostNode, TrapAddr, ReworkName)` 计数器，超 `max_reworks` 则节点 `FAILED`；未超限时：
       - `target == caller`：清空当前节点 `AfterSteps`，调用 `NodeActor.AdvanceForRework` 携带格式化的人类反馈在同一受管分支最新检查点开启新 `Epoch`；
       - `target == worker.<upstream>`：执行与 `StatusFallbackTriggered` 完全一致的下游级联重置 + 目标祖先 `AdvanceForRework`。

---

## 4. 必测 TDD Red → Green 用例清单

- **`internal/trap/spec/schema_test.go` & `internal/planner/trap_test.go`**：
  - 校验平铺 `trap "human"`、`trap "timer"`、`trap "probe"`、`trap "github_pr"` 解码；写 `config {}` 或 `enabled`、`pass_on` 与 `rework.on` 冲突、引用未定义 `option`、`merge.after` 上的 `rework` 省略 `target`、或 `target` 指向非祖先均精确报错。
- **`internal/actor/run/run_actor_test.go`**：
  - `worker.after = [trap.human.review, action.github_pr.open, trap.timer.bake]`：验证 `rework` 选退回时 `worker` 递增 `Epoch` 重做且重跑完整 `after` 链；`require_feedback = true` 空反馈被拒；`max_reworks` 超限标败；`timer` 挂起期间 `ProcessRegistryActor` 已占用槽位数为 `0`。
