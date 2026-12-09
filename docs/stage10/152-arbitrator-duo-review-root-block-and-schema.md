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
     - `harness` 与 `model_provider` 遵循 `sofa` Root 单例正交 0 / 1 / >=2 推导规则（`harness` 省略继承唯一单例、0 个或多个未显式声明报错；`model_provider` 省略继承唯一单例、显式 `null` 豁免继承）；
  3. 在 `internal/planner/config.go` 的 `RegisterBlocks()` 注册 `&arbitratorspec.ArbitratorBlock{}`，并在 `internal/planner/export.go` 将 `arbitrator` 块按 `kind == "arbitrator"` 无损导出至 `.sofaplan`（含 `skill_directories` 路径分类与外部 skill 打包校验）。
- **严禁触碰的禁区**：
  - **严禁**修改 `internal/worker/spec/qc.go`（`qc.arbitrator` 绑定在分片 `153` 完成）；
  - **严禁**修改 `internal/session/*`、`internal/sandbox/*`、`internal/worker/runner/*`、`internal/actor/*`、`web/*`；
  - **严禁**重造或禁用 `golden` 原生的 `for_each` / `depends_on` / `precondition` / `variable` / `locals`。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Create | `internal/arbitrator/spec/registry.go` | 类型注册表（仅注册 `"duo_review"`），`IsRegisteredType(t string) bool` |
| Create | `internal/arbitrator/spec/schema.go` | `ArbitratorBlock`（实现 `golden.PlanBlock`，`AddressLength() == 3`）、`ArbitratorConfig`、`DuoReviewConfig`、`ExpertConfig`、`Decode` / `ExecuteDuringPlan` / `Value()`、`Clone()` |
| Create | `internal/arbitrator/spec/json_codec.go` | `ArbitratorConfig` / `ExpertConfig` 的 JSON 序列化与反序列化辅助（供 `.sofaplan` 与 `applyeval` 复用） |
| Create | `internal/arbitrator/spec/schema_test.go` | 完整表驱动单测（合法解码、默认值、缺 `expert1`/`expert2`、重复块、禁 `sandbox`、未注册类型、非法 `trigger_after_round`、单例 `harness`/`model_provider` 推导） |
| Modify | `internal/planner/config.go` | `RegisterBlocks()` 新增 `golden.RegisterBlock(&arbitratorspec.ArbitratorBlock{})`，同步注入单例解析所需接口 |
| Modify | `internal/planner/export.go` | 将规划好的 `arbitrator` 块导出为 `.sofaplan` 节点（`kind = "arbitrator"`，完整配置键） |
| Create | `internal/planner/arbitrator_test.go` | 端到端 Plan + `.sofaplan` 导出/反序列化往返测试（含 `for_each`、`depends_on`、`precondition`、`skill_directories` 打包校验） |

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
- 在 `internal/planner/config.go` 注册 `&arbitratorspec.ArbitratorBlock{}`；
- 在 `internal/planner/export.go` 新增 `encodeArbitratorConfig`，并与 `skill_directories` 归档收集逻辑对接（确保 `expert1`/`expert2` 的本地外部 skill 目录同样打包入 `.sofaplan`）。

### 3.4 Step 3（Verify & Commit）

```powershell
gofmt -w internal/arbitrator internal/planner
go vet ./...
go test ./... -count=1
```
确认全绿且 `git status` 仅包含本分片文件后，执行原子 `git commit` 与 `git push`。
