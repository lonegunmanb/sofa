# 分片 152：顶层块 `arbitrator "duo_review" "<name>"` Schema、注册表与 `.sofaplan` 导出

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [qc-duo-review-arbitration-design.md](./qc-duo-review-arbitration-design.md) §3.1。
> **前置依赖**：无（纯 HCL 块定义、注册与 `.sofaplan` 导出，零 `worker` / `runner` / `actor` / `web` 改动）。

---

## 1. 本分片唯一目标与禁区（给开发 Agent 的硬边界）

- **唯一目标**：
  1. 新建 `internal/arbitrator/spec` 包，实现与 `action "<type>" "<name>"`、`trap "<type>" "<name>"` 同构的三段地址顶层块 **`arbitrator "<type>" "<name>"`**（`AddressLength() == 3`，平铺语法、无 `config {}`、禁 `enabled`、禁 `sandbox`）；
  2. 注册首个内置协议类型 **`duo_review`**，包含：
     - 可选顶层属性：`trigger_after_round`（正整数，默认 `2`）、`fresh_qc_after_arbitration`（布尔，默认 `true`）、`require_human_confirm_on_override`（布尔，默认 `false`）；
     - 必填无标签嵌套块：**`expert1 {}`** 与 **`expert2 {}`**（各必须且只能出现 1 次），各自支持只读会话配置子集（`harness`、`model_provider`、`model`、`profile`、`reasoning_effort`、`permission`、`tool_ids`、`tool_call_quota`、`allowed_tools`、`disallowed_tools`、`skill_directories`、`skills`、`disabled_skills`、`retry`），**`model` 必填非空**，严格禁止 `sandbox`；
     - `harness` 与 `model_provider` 遵循 `sofa` Root 单例正交 0 / 1 / >=2 推导规则（必须在 `internal/planner/defaults.go` 的 `applyModuleDefaults` 中为省略的 `expert1`/`expert2` AST 注入单例引用以建立 Golden DAG 拓扑依赖边，避免求值顺序竞态）；
     - 校验 `expert1` / `expert2` 的 `tool_ids` 均已通过 `LookupRegisteredTool` 注册，且 `allowed_tools`（非空时不含 `sofa_arbitrator_submit_opinion`）或 `disallowed_tools`（包含 `sofa_arbitrator_submit_opinion`）不会自锁终止协议工具；
  3. 在 `internal/planner/config.go` 的 `RegisterBlocks()` 注册 `&arbitratorspec.ArbitratorBlock{}`，在 `internal/plan/model.go` 的 `validNodeKinds` 注册 `"arbitrator"`，在 `internal/planner/export.go` 导出 `kind == "arbitrator"` 节点，并在 `internal/plan/skills.go` 接入 `arbitrator` 节点的 `skill_directories` 分类重写与外部 skill 打包；
  4. 在 `internal/actor/run/run_actor.go` 的非执行态声明式资源白名单（`seedPlanNodesRecursive`、`reconcilePlanNodesLocked` 第 3048 行 `case "action", "trap":`、`exprBlockAddr`、`isLocalDepSucceeded` 共 4 处）及 `run_test.go`（`nonExecKinds`）中将 `"arbitrator"` 与 `"action"`/`"trap"` 并列登记，确保引用 `arbitrator.duo_review.<name>` 的 Worker 不会被 DAG 依赖永久卡在 `PENDING`。
- **严禁触碰的禁区**：
  - **严禁**修改 `internal/worker/spec/qc.go`（`qc.arbitrator` 绑定在分片 `153` 完成）；
  - **严禁**修改 `RunActor` 除声明式资源白名单外的任何编排/调度状态机逻辑；严禁修改 `MergeActor`、`ProcessRegistryActor`、`NodeActor`、`MCPEventJournalActor`、`internal/session/*`、`internal/sandbox/*`、`internal/worker/runner/*`、`web/*`；
  - **严禁**重造或禁用 `golden` 原生的 `for_each` / `depends_on` / `precondition` / `variable` / `locals`。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Create | `internal/arbitrator/spec/registry.go` | 类型注册表（仅注册 `"duo_review"`），`IsRegisteredType(t string) bool` |
| Create | `internal/arbitrator/spec/schema.go` | `ArbitratorBlock`（实现 `golden.PlanBlock`，`AddressLength() == 3`）、`ArbitratorConfig`、`DuoReviewConfig`、`ExpertConfig`、`Decode` / `ExecuteDuringPlan` / `Value()`、`Clone()` |
| Create | `internal/arbitrator/spec/json_codec.go` | `ArbitratorConfig` / `ExpertConfig` 的 JSON 序列化与反序列化辅助（供 `.sofaplan` 与 `applyeval` 复用） |
| Create | `internal/arbitrator/spec/schema_test.go` | 完整表驱动单测（合法解码、默认值、缺 `expert1`/`expert2`、重复块、禁 `sandbox`、未注册类型、非法 `trigger_after_round`、单例 `harness`/`model_provider` 推导） |
| Modify | `internal/planner/config.go` | `RegisterBlocks()` 新增 `golden.RegisterBlock(&arbitratorspec.ArbitratorBlock{})`，暴露 `LookupRegisteredTool` 等校验接口 |
| Modify | `internal/planner/defaults.go` | `applyModuleDefaults` 为 `arbitrator` 块内 `expert1`/`expert2` 省略的 `harness`/`model_provider` 注入 AST 单例引用以建立 Golden DAG 依赖边 |
| Modify | `internal/plan/model.go`、`internal/plan/display.go` | `validNodeKinds` 新增 `"arbitrator"`，`display.go` 同步纳入非执行态资源展示分类 |
| Modify | `internal/plan/skills.go` | `NormalizeSkillDirectories` / `normalizePlan` 覆盖 `kind == "arbitrator"` 节点的 `expert1`/`expert2` `skill_directories` 分类重写与外部目录打包 |
| Modify | `internal/planner/export.go` | 将规划好的 `arbitrator` 块导出为 `.sofaplan` 节点（`kind = "arbitrator"`，完整配置键） |
| Modify | `internal/actor/run/run_actor.go`、`run_test.go` | 仅白名单登记：`seedPlanNodesRecursive`、`reconcilePlanNodesLocked`（`case "action", "trap":`）、`exprBlockAddr`、`isLocalDepSucceeded`（共 4 处）与 `nonExecKinds` 纳入 `"arbitrator"`（与 `"action"`/`"trap"` 完全同级） |
| Create | `internal/planner/arbitrator_test.go` | 端到端 Plan + `.sofaplan` 导出/反序列化往返测试（含 `for_each`、`depends_on`、`precondition`、`defaults.go` 单例边、`plan/skills.go` 外部技能打包、工具注册与白名单防自锁校验） |

---

## 3. 核心契约与保姆级 TDD 执行步骤

### 3.1 冻结的 Go 结构体与精确报错文案

```go
package spec

const (
    TypeDuoReview                    = "duo_review"
    DefaultTriggerAfterRound         = 2
    DefaultFreshQCAfterArbitration   = true
    DefaultRequireHumanOnOverride    = false
)

type ExpertConfig struct {
    Harness          cty.Value
    HarnessName      string
    ModelProvider    cty.Value
    ModelProviderSet bool
    Model            string
    Profile          string
    ReasoningEffort  string
    Permission       string
    ToolIDs          []string
    ToolCallQuota    map[string]int
    AllowedTools     []string
    DisallowedTools  []string
    SkillDirectories []string
    Skills           []string
    DisabledSkills   []string
    Retry            provider.RetryOverride
}

type DuoReviewConfig struct {
    TriggerAfterRound             int
    FreshQCAfterArbitration       bool
    RequireHumanConfirmOnOverride bool
    Expert1                       ExpertConfig
    Expert2                       ExpertConfig
}

type ArbitratorConfig struct {
    Address   string
    Type      string // "duo_review"
    Name      string
    DuoReview *DuoReviewConfig
}
```

**精确报错文案（测试必须逐字断言子串）**：
- 未注册类型：`unregistered arbitrator: %s`
- 缺少名称标签：`Missing arbitrator block name`
- 顶层未知属性（含 `enabled`、`sandbox`）：`unsupported argument %q in arbitrator block`
- 顶层未知嵌套块（含 `config`、`expert`）：`unsupported block type %q in arbitrator block`
- `expert1` / `expert2` 带标签：`%s block does not accept labels`
- `expert1` / `expert2` 缺失：`arbitrator "duo_review" %q requires both expert1 and expert2 blocks`
- `expert1` / `expert2` 重复：`arbitrator "duo_review" %q allows at most one %s block`
- `expert1` / `expert2` 内部未知属性（含 `sandbox`）：`unsupported argument %q in %s block`
- `expert1` / `expert2` 缺少 `model`：`arbitrator "duo_review" %q %s model is required`
- `trigger_after_round <= 0` 或非整数：`arbitrator "duo_review" %q trigger_after_round must be a positive integer`

### 3.2 Step 1（Red）：编写失败单测

1. 在 `internal/arbitrator/spec/schema_test.go` 覆盖：
   - 最小合法 `arbitrator "duo_review" "default"`（仅配 `expert1 { model = "m1" }` 与 `expert2 { model = "m2" }`），断言默认值 `trigger_after_round == 2`、`fresh_qc_after_arbitration == true`、`require_human_confirm_on_override == false`，`Value()` 返回 `{address, kind="arbitrator", type="duo_review", name}`；
   - 显式覆盖全部可选属性及 `retry {}` 块；
   - 全部 10 条精确报错文案；
   - Root 单例 `harness`（0 个报错、1 个自动绑定、>=2 个未声明报错）与 `model_provider`（1 个自动继承、显式 `null` 豁免）。
2. 在 `internal/planner/arbitrator_test.go` 覆盖：
   - `Plan` 成功生成 `kind == "arbitrator"` 节点并写入 `.sofaplan`；
   - 反序列化 `.sofaplan` 后无损还原 `DuoReviewConfig`；
   - 支持 `for_each` 与 `precondition`。

运行红灯验证：
```powershell
go test ./internal/arbitrator/... ./internal/planner/... -count=1
```

### 3.3 Step 2（Green）：实现与对接

- 参考 `internal/trap/spec/schema.go` 实现 `ArbitratorBlock`（复用 `golden.MetaAttributeNames` / `golden.MetaNestedBlockNames` 做元属性放行，绝不手写拒绝 `for_each`/`depends_on`/`precondition`）；
- 参考 `internal/worker/spec/qc.go` 与 `session_settings.go` 解码 `expert1` / `expert2` 的会话属性（注意：`model` 在 `expert1`/`expert2` 上**必填且非空白**）；
- 在 `internal/planner/config.go` 注册 `&arbitratorspec.ArbitratorBlock{}`，并在 `internal/planner/defaults.go` 注入 `expert1`/`expert2` 单例引用以建立拓扑依赖边；
- 在 `internal/plan/model.go` 的 `validNodeKinds` 注册 `"arbitrator"`，在 `internal/planner/export.go` 新增 `encodeArbitratorConfig`，并在 `internal/plan/skills.go` 中处理 `kind == "arbitrator"` 节点的 `expert1`/`expert2` `skill_directories` 分类重写与外部目录打包；
- 在 `internal/actor/run/run_actor.go` 的 `isLocalDepSucceeded`、`exprBlockAddr`、`seedPlanNodesRecursive` 与 `run_test.go` 的 `nonExecKinds` 中并列登记 `"arbitrator"`。

### 3.4 Step 3（Verify & Commit）

```powershell
gofmt -w internal/arbitrator internal/plan internal/planner internal/actor/run
go vet ./...
go test ./... -count=1
```
确认全绿且 `git status` 仅包含本分片文件后，执行原子 `git commit` 与 `git push`。
