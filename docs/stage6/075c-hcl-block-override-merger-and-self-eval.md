# 分片 075c：节点 HCL 块导出/逆向渲染、Terraform 风格合并引擎与 `self.*` 上下文求值

## 1. 目标与边界

1. 新建零外部进程/网络依赖的纯领域包 `internal/diverge`，提供 `diverge` 所需的两大核心静态/求值原语：
   - **`ExportNodeHCL`（节点可编辑 HCL 源码导出与模块可用符号提取）**：
     - 对静态声明的 `worker`、`dynamic_worker`、`merge` 节点：优先返回该节点已持久化的生效 Override HCL，否则直接从 `.sofaplan` 解压目录 `bundle/` 对应模块的 `.sofa.hcl` AST 中无损提取原始块源码（保留注释、`<<-EOT` heredoc 及 `var.*`/`local.*` 引用表达式）；
     - 对 `dynamic_worker` 已展开的单个动态子分片 `dynamic_worker.<name>[<key>]`：将其已求值的分片配置逆向美化渲染为标准 `worker "<key>" { ... }` HCL 块（多行文本自动使用 `<<-EOT`；`sandbox`、`harness`、`model_provider`、`tool_ids`、`mcp_tool_ids`、`mcp_resource_ids` 反查还原为模块内可读符号引用；**零明文安全铁律**：凡属性值携带 `cty` `SensitiveMark`，一律渲染为 `attr = self.<attr> # sensitive`，严禁将任何敏感明文序列化进导出字符串！）；
     - 同时返回当前模块作用域内可供引用的符号清单 `AvailableSymbols`（`sandboxes`、`harnesses`、`model_providers`、`tools`、`mcp_tools`、`mcp_resources`、`self_attrs`），供前端自动补全与 CLI 参考。
   - **`ApplyHCLOverride`（基于 `hclwrite` 的 Terraform 风格 `merge` / `replace` 合并 + `self.*` 求值 + 契约守卫）**：
     - 严格遵循 Terraform Override Files 合并语义支持 `OverrideModeMerge`（CLI 默认）与 `OverrideModeReplace`（Web UI 整块编辑默认）；
     - 在模块 `EvalContext` 子作用域中注入只读 **`self`** 对象（承载原节点已求值属性快照，含 `prompt`、`system_prompt`、`writable_paths`、`tool_ids`、`mcp_tool_ids`、`qc`、`workers` 等，保留 `SensitiveMark`），原生支持 `"${self.prompt}\n..."`、`concat(self.tool_ids, [go_tool.x.id])`、`merge(self.qc.criteria, ...)` 等增量表达式；
     - 强制实施**拓扑与下游契约锁定守卫**：严禁修改 `upstream`、`depends_on`、`for_each`、`terminate_tool_id`（及终止型 `tool_use`）以及原节点已声明的 `artifact` / `import_artifact` 名称与路径契约；切换 `sandbox` 时自动按新沙箱是否为 `runtime = "host"` 重新绑定 `artifact()` / `import_artifact` 路径（`/.sofa/...` vs `.sofa/...`）。

**前置依赖**：`056`, `056b`。

---

## 2. 涉及包与文件清单（严格限定 5 个核心文件）

- `internal/diverge/types.go`（新增：导出视图、`OverrideMode`、结构化行列号诊断错误 `Diagnostic`）
- `internal/diverge/export_hcl.go`（新增：静态块 AST 切片、动态子分片逆向 HCL 渲染器与敏感值 `self.<attr>` 占位、模块符号扫描）
- `internal/diverge/merge_eval.go`（新增：`hclwrite` `merge`/`replace` 合并器、裸属性自动包裹、`self` 上下文绑定、重解码与不可变契约比对）
- `internal/diverge/export_hcl_test.go`（新增）
- `internal/diverge/merge_eval_test.go`（新增）

---

## 3. 保姆级实现细则与防坑约束

### 3.1 核心数据结构（`internal/diverge/types.go`）

```go
package diverge

type OverrideMode string

const (
    OverrideModeMerge   OverrideMode = "merge"   // Terraform _override.tf style (CLI default)
    OverrideModeReplace OverrideMode = "replace" // Full HCL block replacement (Web UI default)
)

type AvailableSymbols struct {
    Sandboxes      []string `json:"sandboxes,omitempty"`       // e.g. ["sandbox.go_dev"]
    Harnesses      []string `json:"harnesses,omitempty"`       // e.g. ["harness.copilot", "harness.agy"]
    ModelProviders []string `json:"model_providers,omitempty"` // e.g. ["model_provider.work"]
    Tools          []string `json:"tools,omitempty"`           // e.g. ["go_tool.submit_slice_plan.id"]
    MCPTools       []string `json:"mcp_tools,omitempty"`       // e.g. ["mcp.github.tool.search.id"]
    MCPResources   []string `json:"mcp_resources,omitempty"`
    SelfAttrs      []string `json:"self_attrs,omitempty"`      // e.g. ["self.prompt", "self.system_prompt", "self.tool_ids", "self.writable_paths", "self.qc.criteria"]
}

type Diagnostic struct {
    NodeAddr string `json:"node_addr,omitempty"`
    Summary  string `json:"summary"`
    Detail   string `json:"detail,omitempty"`
    Line     int    `json:"line,omitempty"`   // 1-based line in submitted override HCL
    Column   int    `json:"column,omitempty"` // 1-based column in submitted override HCL
}
```

### 3.2 Terraform 风格合并细则与裸属性包裹（`internal/diverge/merge_eval.go`）

1. **输入归一化与多节点块解析**：
   - 单节点快捷输入 `WrapInlineBodyIfNeeded(targetCanonAddr, targetKind, targetShortName, rawHCL)`：先用 `hclsyntax.ParseConfig` 解析 `rawHCL`；若其顶层仅包含 `Attributes`（或 `qc`/`retry`/`gatekeeper` 等内部子块）而不含外层 `worker`/`dynamic_worker`/`merge` 块头，则自动包裹为 `<targetKind> "<targetShortName>" {\n<rawHCL>\n}`（注意记录包裹偏移行数 `lineOffset = 1`，报错返回 `Diagnostic.Line` 时扣减偏移以精确对准用户输入行！）；
   - 多节点 Override 文件解析 `ParseOverrideFile(rawHCL, defaultModulePrefix)`：支持顶层块标签写模块内短名（如 `worker "plan_slices"`）或完整规范地址（如 `worker "module.sub.worker.review"`、`worker "dynamic_worker.implement_slices[\"071-logs\"]"`）。
2. **`OverrideModeMerge` vs `OverrideModeReplace`**：
   - **`OverrideModeReplace`**：直接以用户提交的块 AST 作为目标块（但若用户对已声明的 `artifact` / `import_artifact` 保持原样写出则校验一致；若试图增删改 `artifact` / `import_artifact`、`upstream`、`depends_on`、`for_each`、`terminate_tool_id` 则立即产出 `Diagnostic` 拒绝）；
   - **`OverrideModeMerge`**（基于 `hclwrite.Block` 合并）：
     - **顶层属性**：Override 中出现的属性替换原块同名属性；显式写 `attr = null`（针对可选属性如 `timeout = null`、`model_provider = null`、`profile = null`）等价于置空该可选属性；未出现的属性保留原块定义；
     - **单例嵌套块 `qc {}` 与 `retry {}`**：对齐 Terraform `lifecycle {}` 合并规则，若原块与 Override 块同时存在 `qc {}`（或 `retry {}`），**按内部属性逐项合并**（如 CLI 仅写 `qc { model = "gemini-2.5-pro" }` 时自动保留原 `qc` 的 `harness`、`criteria` 与 `gatekeeper`）；若在 Override 的 `qc {}` 内显式写出了 `gatekeeper` 子块，则按 Terraform 列表子块规则替换原 `qc` 内的全部 `gatekeeper` 子块；
     - **重复列表嵌套块（`tool_use`、`fallback`）**：若 Override 块中声明了至少一个同类型子块，则整组替换原块中该类型的所有子块（但若原块含有 `terminate = true` 的 `tool_use`，替换后必须依然保留完全相同的终止工具契约）。
3. **`self.*` 绑定与宿主/容器制品路径自动重绑**：
   - 先在未覆盖的原配置上求值构建只读 `cty.ObjectVal` 绑定到子 `EvalContext.Variables["self"]`；
   - 解析合并后的 HCL 块时，先根据新块绑定的 `sandbox` 判定 `newHostSandbox := workerspec.SandboxRuntimeIsHost(newSandbox)`，再调用 `attachWorkerLocals(..., newHostSandbox)` 重新绑定 `artifact()` 函数与 `import_artifact` 变量，最后走标准 `WorkerBlock.Decode` / `EvalDynamicWorkerList` / `EvalMergeBase`——从而保证当 `sandbox` 在容器与宿主机间切换时，`${artifact("summary").path}` 自动在 `/.sofa/artifacts/...` 与 `.sofa/artifacts/...` 之间精确切换，且 100% 复用 `golden` 与 `workerspec` 的原生校验。

---

## 4. 必测 TDD Red → Green 用例清单

1. **`TestExportNodeHCL_StaticAndDynamicSensitiveMasking`（`export_hcl_test.go`）**：
   - 静态 `worker` 与 `dynamic_worker` 原样导出 `.sofa.hcl` 源码块及 `AvailableSymbols`；
   - 动态子分片 `dynamic_worker.implement_slices["071-logs"]` 逆向导出合法的 `worker "071-logs" { ... }` HCL，且当原 `prompt` 混入了 `sensitive = true` 的变量密文 `"sk-top-secret"` 时，导出的 HCL 文本**绝不包含 `"sk-top-secret"`**，而是渲染为 `prompt = self.prompt`；将该导出文本原样按 `OverrideModeReplace` 送回 `ApplyHCLOverride`，求值结果无损还原完整敏感 `prompt`！
2. **`TestApplyHCLOverride_MergeSingletonQCAndSelfExpressions`（`merge_eval_test.go`）**：
   - 验证裸属性 `model = "claude-opus-4-6"` 自动包裹合并；
   - 验证 `qc { model = "gemini-2.5-pro" }` 在 `OverrideModeMerge` 下保留原 `qc.harness`、`qc.criteria` 与 `gatekeeper`；
   - 验证 `prompt = "${self.prompt}\nFix race"`、`tool_ids = concat(self.tool_ids, [go_tool.extra.id])`、`writable_paths = concat(self.writable_paths, ["cmd/**"])` 在 `OverrideModeMerge` 下正确求值；
   - 验证 `OverrideModeReplace` 下删掉原块中的 `disallowed_tools = ["bash"]` 后，解码产物的 `DisallowedTools` 确实为空（不从原块复活）；
   - 验证从容器 `sandbox` 切换到 `host` `sandbox` 时，`${artifact("summary").path}` 自动重算为 `.sofa/artifacts/summary.md`。
3. **`TestApplyHCLOverride_LocksTopologyAndOutputContracts`（`merge_eval_test.go`）**：
   - 断言修改 `upstream`、添加 `depends_on`/`for_each`、修改/删除 `terminate_tool_id` 或增删改 `artifact` 块时立即失败，且返回的 `Diagnostic` 包含准确的 1-based `Line` 与 `Column`。
