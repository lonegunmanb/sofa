# 分片 113：节点 Worker 完整配置结构化投影与 Web UI `NodeInlinePanel` 配置视图

## 1. 目标与边界

解决 Web UI `Runs` 详情页在图内展开面板 `NodeInlinePanel.vue` 中**无法查看 Worker 配置（`harness`、`sandbox`、`model`、`model_provider`、执行/工具/QC/Gatekeeper/Fallback/Prompt 等参数）**的体验缺口：

1. **后端结构化配置投影（覆盖运行态与 `PENDING` 未调度态 + 严格零密钥脱敏）**：
   - 在 `internal/actor/node` 新增纯函数 `workerConfigSummaryFromDispatch(*DispatchSpec) *WorkerConfigSummary`，由 `NodeActor.GetState` 附带返回脱敏后的完整生效配置 `WorkerConfig`（`source = "dispatch"`），保留并兼容既有 `WorkerSession` / `QCSession` 字段；
   - 在 `internal/server` 新增 `node_config.go`：当 `GET /api/v1/runs/{run_id}/nodes/{node_addr}` 查询 worker 类节点（`worker` / `dynamic_worker` 分片 / `serialized_worker` 分片）且**非 `projection=board`** 时：
     - 优先使用 `NodeActor` 返回的权威 `WorkerConfig`（`source = "dispatch"`）；
     - 若节点尚未调度（`PENDING`，`ns.WorkerConfig == nil`），基于已有按 `PlanSHA256` 缓存的 `s.loadPlanArchive(ctx, runState)` 静态解析 compiled plan 中的节点配置（`source = "plan"`），并同步补齐 `WorkerSession` / `QCSession`（`Configured: true, Runtime: nil`），使尚未运行的 `PENDING` 节点也能立即看到完整配置；
     - 严格执行零明文密钥脱敏：永不输出 `provider.APIKey`、`provider.BearerToken`、`provider.Headers` 值、带 `marks.Sensitive` 标记的 `cty.Value` 或敏感变量明文；
     - 严格遵循 `projection=board` 极速路径：`boardOnly == true` 时绝不加载 `.sofaplan` 或日志归档。
2. **前端 `NodeInlinePanel` 顶部精简配置芯片 + 第 4 个 `Config` Tab**：
   - 在 `NodeInlinePanel.vue` 标签栏下方新增一行精简配置芯片栏（展示 `model`、`harness`、`sandbox` 最多 3 枚芯片；点击任意芯片直接切到 `Config` Tab）；
   - 新增第 4 个 Tab **`Config`**（与 `Logs`、`Diary & Artifacts`、`Actions` 并列，默认激活 Tab 保持 `Logs` 不变），抽离独立子组件 `web/src/components/NodeConfigTab.vue` 展示：
     - `Worker Session` / `QC Session` 摘要卡（含运行态 `active_phase` / `session_id` / `round` / token `usage`）；
     - 解析后的 `Sandbox`、`Harness`、`Model Provider` 基础设施明细；
     - 执行与工具参数（`permission`、`writable_paths`、`timeout`、`checkpoint_*`、`max_protocol_attempts`、`retry`、`tool_ids`、`mcp_*`、`allowed/disallowed_tools`、`tool_call_quota`、`skills`、`artifacts`/`imports` 声明）；
     - 默认折叠的 `System Prompt` / `Prompt`、`QC Criteria & Gatekeepers`、`Fallbacks`；
     - 默认收起的 **`Effective HCL`** 折叠区：仅在用户点击展开时按需调用已有 `getNodeHCL(runId, nodeAddr)` 展示完整生效 HCL（只读 + 一键复制）。
3. **验证与静态产物同步**：
   - 补齐 Go 单元测试（`internal/actor/node`、`internal/server`）与 Vue Vitest 单测（`NodeConfigTab.spec.ts`、`NodeInlinePanel.spec.ts`），运行 `npm --prefix web run typecheck`、`npm --prefix web test -- --run`、`go test ./... -count=1` 与 `go run ./scripts/build-webui.go` 同步 `internal/webui/dist/`。

**前置依赖**：无（基于 `main` 现网 `NodeInlinePanel` 与 `diverge` `/hcl` 接口即可独立交付；无人工 UI `/grill-me` 门禁）。

---

## 2. 涉及包与文件清单（严格限定核心文件边界）

| 层级 | 文件路径 | 操作类型 | 核心职责 |
| :--- | :--- | :--- | :--- |
| 后端 Node Actor | `internal/actor/node/config_summary.go` | 新增 | `WorkerConfigSummary` 及子 DTO 定义、`workerConfigSummaryFromDispatch` 与零明文脱敏实现 |
| 后端 Node Actor | `internal/actor/node/types.go`、`internal/actor/node/actor.go` | 修改 | `GetNodeStateResp` 新增 `WorkerConfig *WorkerConfigSummary` 字段并在 `GetState` 填充 |
| 后端 ApplyEval | `internal/applyeval/eval.go` | 修改 | 导出只读辅助 `DecodeWorkerConfigFromPlanVal` 供服务端静态解析 `PENDING` 节点复用 |
| 后端 Server | `internal/server/node_config.go` | 新增 | `PENDING` 节点 `.sofaplan` 静态配置解析、敏感变量脱敏、`WorkerSession`/`QCSession` 兜底合成 |
| 后端 Server | `internal/server/handlers.go` | 修改 | `NodeDetailResponse` 新增 `WorkerConfig` 字段并在 `handleGetNode` 接入（跳过 `boardOnly`） |
| 后端单测 | `internal/actor/node/config_summary_test.go`、`internal/server/node_config_test.go` | 新增 | 覆盖 dispatch 投影、PENDING 静态解析、零密钥脱敏、dynamic/serialized 分片与 `projection=board` 不读归档 |
| 前端 API 类型 | `web/src/api/types.ts` | 修改 | 新增 `WorkerConfigSummary` 及子接口，扩展 `NodeDetailResponse.worker_config` |
| 前端组件 | `web/src/components/NodeConfigTab.vue` | 新增 | 独立配置展示面板（Session 卡、基础设施、执行/工具、Prompt、QC/Gatekeeper、Fallback、懒加载 HCL） |
| 前端组件 | `web/src/components/NodeInlinePanel.vue` | 修改 | 接入顶部精简配置芯片栏与第 4 个 `Config` Tab（死守 `v-show` 与高度链红线） |
| 前端单测 | `web/src/components/NodeConfigTab.spec.ts`（新增）、`web/src/components/NodeInlinePanel.spec.ts`（修改） | 新增/修改 | 覆盖芯片展示与跳转、脱敏/PENDING 态、懒加载 `/hcl` 防串味、既有全部单测回归 |
| 内嵌静态产物 | `internal/webui/dist/*` | 脚本生成 | 执行 `go run ./scripts/build-webui.go` 自动同步 |

---

## 3. 必须死守的防翻车红线（NON-NEGOTIABLE）

1. **绝不泄露任何密钥明文**：
   - `ResolvedProviderSummary` **严禁**包含 `APIKey`、`BearerToken` 或 `Headers` 的值；仅允许输出 `api_key_ref`、`bearer_token_ref`、布尔标记 `has_inline_api_key` / `has_inline_bearer_token` 及排序后的 `header_keys`（仅键名）；
   - `ResolvedHarnessSummary.Options` 必须递归遍历 `cty.Value`：遇到 `marks.Sensitive` 标记或键名匹配 `(?i)(token|secret|password|api_?key|authorization|private_?key)` 的叶子值一律替换为 `"[REDACTED]"`；
   - `Prompt`、`SystemPrompt`、`QCPrompt`、`QC.Criteria` 若源 `cty.Value` 携带 `marks.Sensitive` 标记，一律替换为 `"[REDACTED]"` 并置 `*_masked = true`；同时在 `server` 层收集 plan 中所有 `Sensitive == true` 的输入变量值构造 `redact.Redactor` 进行兜底清洗。
2. **`projection=board` 零 I/O 红线**：
   - `handleGetNode` 在 `boardOnly == true`（`?projection=board`）时**严禁**调用 `s.loadPlanArchive`，保持 `TestGetNodeBoardProjectionSkipsLogArchive` 100% 绿灯。
3. **静态解析 Best-Effort 红线**：
   - 若 `s.cfg.BlobStore == nil`、`runState.PlanBlobKey == ""`、`loadPlanArchive` 失败或动态分片表达式依赖未就绪的上游输出，**严禁**令 `GET /api/v1/runs/{run_id}/nodes/{node_addr}` 返回 `500`；必须降级为尽量填充已知字段（延迟字段标 `*_deferred: true`）或直接省略 `worker_config`。
4. **严禁破坏 `DagCanvas` / `NodeInlinePanel` 既有红线**：
   - 严禁修改 `web/src/lib/dagLayout.ts` 导出的 10 个几何常量；
   - 严禁删除 `web/src/components/NodeInspectorDrawer.vue`；
   - `NodeInlinePanel.vue` 的 4 个 Tab `<section>`（`logs`、`config`、`diary`、`actions`）**必须全部使用 `v-show`**，绝不能改为 `v-if`；
   - 默认激活 Tab 必须保持 `activeTab = ref<Tab>('logs')`；
   - 严禁对 worker 类节点增加任何 `listDecisions` 调用；
   - `NodeConfigTab.vue` 中的 `Effective HCL` 折叠区**严禁**在组件挂载或切入 `Config` Tab 时自动请求 `getNodeHCL`，只能在用户手动展开 `<details>` 时按需触发。

---

## 4. 保姆级后端实现细则

### 4.1 统一 Wire DTO 定义（`internal/actor/node/config_summary.go`）

在 `internal/actor/node/config_summary.go` 定义以下可 JSON 序列化的纯结构化投影类型（字段均使用 `lower_snake_case` + `omitempty`）：

```go
package node

// WorkerConfigSummary is the sanitized, read-only configuration projection of a worker node.
// Source is "dispatch" when derived from NodeActor's authoritative DispatchSpec, or "plan"
// when statically projected from the compiled .sofaplan for an undispatched (PENDING) node.
type WorkerConfigSummary struct {
	Source              string                    `json:"source"` // "dispatch" | "plan"
	Model               string                    `json:"model,omitempty"`
	Profile             string                    `json:"profile,omitempty"`
	ReasoningEffort     string                    `json:"reasoning_effort,omitempty"`
	Harness             *ResolvedHarnessSummary   `json:"harness,omitempty"`
	Sandbox             *ResolvedSandboxSummary   `json:"sandbox,omitempty"`
	ModelProvider       *ResolvedProviderSummary  `json:"model_provider,omitempty"`
	UpstreamRef         string                    `json:"upstream_ref,omitempty"`
	UpstreamExpr        string                    `json:"upstream_expr,omitempty"`
	BaseSHA             string                    `json:"base_sha,omitempty"`
	RequiredArch        string                    `json:"required_arch,omitempty"`
	Permission          string                    `json:"permission,omitempty"`
	WritablePaths       []string                  `json:"writable_paths,omitempty"`
	Timeout             string                    `json:"timeout,omitempty"`
	CheckpointRounds    int                       `json:"checkpoint_rounds,omitempty"`
	CheckpointToolCalls int                       `json:"checkpoint_tool_calls,omitempty"`
	CheckpointInterval  string                    `json:"checkpoint_interval,omitempty"`
	MaxProtocolAttempts int                       `json:"max_protocol_attempts,omitempty"`
	Retry               *RetrySummary             `json:"retry,omitempty"`
	ToolIDs             []string                  `json:"tool_ids,omitempty"`
	MCPToolIDs          []string                  `json:"mcp_tool_ids,omitempty"`
	MCPResourceIDs      []string                  `json:"mcp_resource_ids,omitempty"`
	TerminateToolID     string                    `json:"terminate_tool_id,omitempty"`
	AllowedTools        []string                  `json:"allowed_tools,omitempty"`
	DisallowedTools     []string                  `json:"disallowed_tools,omitempty"`
	ToolCallQuota       map[string]int            `json:"tool_call_quota,omitempty"`
	SkillDirectories    []string                  `json:"skill_directories,omitempty"`
	Skills              []string                  `json:"skills,omitempty"`
	DisabledSkills      []string                  `json:"disabled_skills,omitempty"`
	Artifacts           []ArtifactDeclSummary     `json:"artifacts,omitempty"`
	Imports             []ImportArtifactSummary   `json:"imports,omitempty"`
	SystemPrompt        string                    `json:"system_prompt,omitempty"`
	SystemPromptMasked  bool                      `json:"system_prompt_masked,omitempty"`
	SystemPromptDeferred bool                     `json:"system_prompt_deferred,omitempty"`
	Prompt              string                    `json:"prompt,omitempty"`
	PromptMasked        bool                      `json:"prompt_masked,omitempty"`
	PromptDeferred      bool                      `json:"prompt_deferred,omitempty"`
	QC                  *WorkerQCSummary          `json:"qc,omitempty"`
	Fallbacks           []FallbackSummary         `json:"fallbacks,omitempty"`
}

type ResolvedSandboxSummary struct {
	Address          string                       `json:"address,omitempty"`
	Runtime          string                       `json:"runtime,omitempty"`
	Image            string                       `json:"image,omitempty"`
	Network          string                       `json:"network,omitempty"`
	Resources        *sandboxspec.ResourcesSpec   `json:"resources,omitempty"`
	Constraints      []sandboxspec.ConstraintSpec `json:"constraints,omitempty"`
	Affinities       []sandboxspec.AffinitySpec   `json:"affinities,omitempty"`
	Mounts           []SandboxMountSummary        `json:"mounts,omitempty"`
	ContainerNesting *sandboxspec.ContainerNestingSpec `json:"container_nesting,omitempty"`
}

type SandboxMountSummary struct {
	Source   string `json:"source"`
	Target   string `json:"target"`
	ReadOnly bool   `json:"read_only,omitempty"`
}

type ResolvedHarnessSummary struct {
	Address   string            `json:"address,omitempty"`
	Name      string            `json:"name,omitempty"`
	Source    string            `json:"source,omitempty"`
	Version   string            `json:"version,omitempty"`
	Signature string            `json:"signature,omitempty"`
	EnvRefs   map[string]string `json:"env_refs,omitempty"`
	Options   map[string]any    `json:"options,omitempty"`
}

type ResolvedProviderSummary struct {
	Address              string        `json:"address,omitempty"`
	Type                 string        `json:"type,omitempty"`
	Endpoint             string        `json:"endpoint,omitempty"`
	WireAPI              string        `json:"wire_api,omitempty"`
	Transport            string        `json:"transport,omitempty"`
	APIKeyRef            string        `json:"api_key_ref,omitempty"`
	BearerTokenRef       string        `json:"bearer_token_ref,omitempty"`
	HasInlineAPIKey      bool          `json:"has_inline_api_key,omitempty"`
	HasInlineBearerToken bool          `json:"has_inline_bearer_token,omitempty"`
	HeaderKeys           []string      `json:"header_keys,omitempty"`
	Retry                *RetrySummary `json:"retry,omitempty"`
}

type RetrySummary struct {
	LifecycleRetries  *int     `json:"lifecycle_retries,omitempty"`
	ModelCallRetries  *int     `json:"model_call_retries,omitempty"`
	Interval          string   `json:"interval,omitempty"`
	MaxInterval       string   `json:"max_interval,omitempty"`
	ErrorMessageRegex []string `json:"error_message_regex,omitempty"`
}

type ArtifactDeclSummary struct {
	Name string `json:"name"`
	Type string `json:"type,omitempty"`
}

type ImportArtifactSummary struct {
	Name string `json:"name"`
	Desc string `json:"desc,omitempty"`
}

type GatekeeperSummary struct {
	Name             string   `json:"name"`
	Command          []string `json:"command,omitempty"`
	WorkingDir       string   `json:"working_dir,omitempty"`
	Timeout          string   `json:"timeout,omitempty"`
	ExpectExitCode   int      `json:"expect_exit_code,omitempty"`
	RequireCleanTree bool     `json:"require_clean_worktree"`
}

type WorkerQCSummary struct {
	Model                  string              `json:"model,omitempty"`
	Profile                string              `json:"profile,omitempty"`
	ReasoningEffort        string              `json:"reasoning_effort,omitempty"`
	ModelProvider          string              `json:"model_provider,omitempty"`
	Harness                string              `json:"harness,omitempty"`
	Sandbox                string              `json:"sandbox,omitempty"`
	Permission             string              `json:"permission,omitempty"`
	MaxQCRounds            int                 `json:"max_qc_rounds,omitempty"`
	MaxQCNegotiationRounds int                 `json:"max_qc_negotiation_rounds,omitempty"`
	MaxGatekeeperReworks   int                 `json:"max_gatekeeper_reworks,omitempty"`
	Criteria               map[string]string   `json:"criteria,omitempty"`
	CriteriaMasked         bool                `json:"criteria_masked,omitempty"`
	CriteriaDeferred       bool                `json:"criteria_deferred,omitempty"`
	Gatekeepers            []GatekeeperSummary `json:"gatekeepers,omitempty"`
	ToolIDs                []string            `json:"tool_ids,omitempty"`
	AllowedTools           []string            `json:"allowed_tools,omitempty"`
	DisallowedTools        []string            `json:"disallowed_tools,omitempty"`
	ToolCallQuota          map[string]int      `json:"tool_call_quota,omitempty"`
	SkillDirectories       []string            `json:"skill_directories,omitempty"`
	Skills                 []string            `json:"skills,omitempty"`
	DisabledSkills         []string            `json:"disabled_skills,omitempty"`
	Retry                  *RetrySummary       `json:"retry,omitempty"`
}

type FallbackSummary struct {
	Name       string   `json:"name"`
	On         []string `json:"on,omitempty"`
	Target     string   `json:"target,omitempty"`
	MaxReworks int      `json:"max_reworks,omitempty"`
	Artifacts  []string `json:"artifacts,omitempty"`
}
```

### 4.2 `NodeActor` 侧转换实现（`internal/actor/node/config_summary.go` & `actor.go`）

1. 实现 `BuildWorkerConfigSummary(source string, worker workerspec.Config, sandboxes map[string]sandboxspec.SandboxConfig, harnesses map[string]harnessspec.HarnessConfig, providers map[string]provider.Config, extra ...)`（导出供 `internal/server` 复用，避免双份转换逻辑）：
   - **地址提取**：复用 `workerspec.BlockAddress(worker.Sandbox)`、`workerspec.BlockAddress(worker.Harness)`、`workerspec.BlockAddress(worker.ModelProvider)`；
   - **资源明细查表**：分别从 `sandboxes[addr]`、`harnesses[addr]`、`providers[addr]` 查找完整配置；若查表未命中但 `addr != ""`，依然返回仅含 `Address: addr` 的结构体，确保引用地址不丢失；
   - **Provider 脱敏**：
     - `HasInlineAPIKey = p.APIKey != nil && strings.TrimSpace(*p.APIKey) != ""`
     - `HasInlineBearerToken = p.BearerToken != nil && strings.TrimSpace(*p.BearerToken) != ""`
     - `HeaderKeys`：仅从 `p.Headers`（`UnmarkDeep()` 后为 Object/Map）提取键名并按字典序排序，绝不读取值；
   - **Harness Options 脱敏**：
     - 实现 `sanitizeCtyToAny(val cty.Value, keyHint string) any`：若 `val.HasMark(marks.Sensitive)` 或 `isSensitiveKey(keyHint)`，直接返回 `"[REDACTED]"`；若 `!val.IsKnown()` 返回 `"(known after apply)"`；若 `val.IsNull()` 返回 `nil`；Object/Map 递归脱敏并按 key 构造 `map[string]any`；List/Tuple/Set 递归构造 `[]any`；
   - **Prompt / SystemPrompt / QC Criteria 提取**：
     - Dispatch 模式下优先检查 `worker.Prompt` / `worker.SystemPrompt` 是否含敏感标记（`hasSensitiveMark(val)`）：若含敏感标记，直接置 `"[REDACTED]"` + `*_masked = true`；否则优先使用 `dispatch.Prompt` / `dispatch.SystemPrompt`（或从已知 string `cty.Value` 提取）；
     - Plan 静态模式下若 `cty.Value` 非 Known（`!unmarked.IsKnown()`），置 `*_deferred = true` 且文本留空；
   - **稳定排序**：`Artifacts` 按 `Name` 升序、`Imports` 按 `Name` 升序、`HeaderKeys` 按字典序升序，保证 JSON 输出确定性（便于单测与前端稳定渲染）；
   - **超时格式化**：`Timeout` 优先取 `worker.TimeoutRaw`，若空且 `worker.Timeout != nil` 取 `worker.Timeout.String()`；`CheckpointInterval` 在 `> 0` 时取 `worker.CheckpointInterval.String()`。
2. 在 `internal/actor/node/types.go` 的 `GetNodeStateResp` 中新增：
   ```go
   WorkerConfig *WorkerConfigSummary `json:"worker_config,omitempty"`
   ```
3. 在 `internal/actor/node/actor.go` 的 `GetState`（第 `1711` 行附近）调用 `workerConfig := workerConfigSummaryFromDispatch(state.Dispatch)` 并填入返回值。

### 4.3 `Server` 侧 `PENDING` 静态解析与 `handleGetNode` 接入（`internal/server/node_config.go` & `handlers.go`）

1. 在 `internal/applyeval/eval.go` 导出薄包装函数：
   ```go
   // DecodeWorkerConfigFromPlanVal decodes the statically known fields of a planned worker node.
   func DecodeWorkerConfigFromPlanVal(val cty.Value, scope string) (workerspec.Config, error) {
       return decodeWorkerConfigFromPlanVal(val, scope)
   }
   ```
2. 在 `internal/server/node_config.go` 实现 `resolveStaticWorkerConfig(ctx context.Context, runState *run.GetRunStateResp, summary *run.NodeRunSummary, canon string) (*node.WorkerConfigSummary, *NodeSessionDetail, *NodeSessionDetail)`：
   - 仅当 `s.cfg.BlobStore != nil && strings.TrimSpace(runState.PlanBlobKey) != ""` 时调用 `s.loadPlanArchive(ctx, runState)`；失败直接返回 `(nil, nil, nil)`；
   - 调用 `locatePlanNode(loaded.Plan, canon)` 找到 `planned, scope, parents, _, ok`；
   - 解码 `workerspec.Config`：
     - 若 `summary.ParentDynamicAddr != ""`：
       - 若 `planned.Kind == "dynamic_worker"`：复用 `dynamicWorkerItem(scope, parents, planned, dynamicInstanceKey(canon))`；
       - 若 `planned.Kind == "serialized_worker"`：通过 `scopeEvalContext(scope, parents)` + `applyeval.EvalSerializedWorkerSlice(...)` 解析对应切片；
     - 否则若 `planned.Kind == "worker"`：调用 `applyeval.DecodeWorkerConfigFromPlanVal(planned.Config, canon)`；
     - 其余非 worker 节点直接返回 `(nil, nil, nil)`。
   - 从 `scope`（及 `parents` 祖先 plan）收集同作用域的 `sandbox`、`harness`、`model_provider` 资源节点并解码为只读 map，调用 `node.BuildWorkerConfigSummary("plan", cfg, sandboxes, harnesses, providers)`；
   - **敏感变量值兜底脱敏**：遍历 `loaded.Plan.Variables()`（及 `scope.Variables()`）收集 `Sensitive == true` 的字符串值，用 `internal/redact.New(secrets)` 清洗 `WorkerConfigSummary` 中的 `Prompt`、`SystemPrompt`、`QC.Criteria`；
   - 同时由 `cfg` 合成 `workerSession` 与 `qcSession`（`Configured: true`），供 `handleGetNode` 在 `detail.WorkerSession == nil` 时回填。
3. 在 `internal/server/handlers.go`：
   - `NodeDetailResponse` 新增：
     ```go
     WorkerConfig *node.WorkerConfigSummary `json:"worker_config,omitempty"`
     ```
   - `handleGetNode` 中：
     - `ns != nil && sum.Kind == "worker"` 分支：赋值 `detail.WorkerConfig = ns.WorkerConfig`；
     - 若 `!boardOnly && detail.WorkerConfig == nil && (sum.Kind == "worker" || sum.ParentDynamicAddr != "")`：
       调用 `s.resolveStaticWorkerConfig(r.Context(), runState, sum, canonical)` 填充 `detail.WorkerConfig`，并在 `detail.WorkerSession == nil` / `detail.QCSession == nil` 时补齐对应 Session 摘要；
     - **兜底脱敏**：即便 `detail.WorkerConfig` 来自 `NodeActor`（`source = "dispatch"`），若 run 存在敏感变量或已注入的 redactor，仍做一次 `redactWorkerConfigSummary` 确保万无一失（注意：`boardOnly == true` 时不读 plan 归档）。

---

## 5. 保姆级前端实现细则

### 5.1 API 类型扩展（`web/src/api/types.ts`）

1. 新增与后端 1:1 对应的只读 TypeScript 接口：`WorkerConfigSummary`、`ResolvedSandboxSummary`、`SandboxMountSummary`、`ResolvedHarnessSummary`、`ResolvedProviderSummary`、`RetrySummary`、`ArtifactDeclSummary`、`ImportArtifactSummary`、`GatekeeperSummary`、`WorkerQCSummary`、`FallbackSummary`。
2. 在 `NodeDetailResponse` 中追加：
   ```ts
   worker_config?: WorkerConfigSummary
   ```

### 5.2 新增独立组件 `web/src/components/NodeConfigTab.vue`

Props：`runId: string`、`nodeAddr: string`、`detail: NodeDetailResponse | null`。

布局与交互规格（适配 `456 × 336 px` 展开卡片，所有长文本不撑破横向宽度）：
1. **顶部状态条**：
   - 若 `detail?.worker_config?.source === 'plan'`，显示徽标 `Static plan · not dispatched yet`（`data-testid="config-source-plan"`）；
   - 若 `source === 'dispatch'`，显示 `Effective dispatch`（`data-testid="config-source-dispatch"`）。
   - 若当前节点既无 `worker_session` 也无 `worker_config`（例如 `merge` / `action` / `trap` 节点），展示轻量空态提示 `"No worker configuration for this node kind."`，并仍保留下方的 `Effective HCL` 折叠区（对 `merge` 节点依然可用）。
2. **Worker Session 摘要卡**（`data-testid="inline-worker-session-card"`）：
   - 2 列紧凑 `meta-grid`：`Model`、`Profile`、`Reasoning Effort`、`Model Provider`、`Harness`、`Sandbox`；
   - 若有运行态：`Active Phase`、`Session ID`、`Round`、以及 Token 用量行（`input · output · reasoning · cache read`，复用千分位格式化）。
3. **基础设施折叠详情**（`<details>` 默认收起，标题显示摘要，如 `Sandbox · podman · ubuntu:24.04`、`Harness · copilot@v1.2.0`、`Model Provider · openai`）：
   - **Sandbox**：`runtime`、`image`、`network`、`cpus` / `memory` / `devices`、`constraints`、`affinities`、`mounts`、`container_nesting`；
   - **Harness**：`name`、`source`、`version`、`signature`、`env_refs`（键 → Secret 引用名）、`options`（脱敏后 JSON `<pre>`）；
   - **Model Provider**：`type`、`endpoint`、`wire_api`、`transport`、`api_key_ref` / `bearer_token_ref`、内联凭据存在标识（`inline secret configured` 而非值）、`header_keys`（仅键名）、`retry`。
4. **Execution & Tools 区块**（仅渲染非空项，避免大段 `—` 噪音）：
   - `permission`、`writable_paths`、`timeout`、`checkpoint_rounds` / `checkpoint_tool_calls` / `checkpoint_interval`、`max_protocol_attempts`、`required_arch`、`upstream_ref` / `base_sha`、`retry`；
   - `tool_ids`、`mcp_tool_ids`、`mcp_resource_ids`、`terminate_tool_id`、`allowed_tools`、`disallowed_tools`、`tool_call_quota`、`skills`、`skill_directories`、`disabled_skills`、`artifacts`（声明）、`imports`（声明）。
5. **Prompts 折叠区块**（`<details data-testid="config-prompts-disclosure">`，默认收起）：
   - 分别渲染 `System Prompt` 与 `Prompt`；
   - 若 `*_masked` 显示 `Masked (sensitive)` 徽标；若 `*_deferred` 显示 `Deferred until upstream completes`；否则以等宽 `<pre>`（支持折行 `white-space: pre-wrap; word-break: break-word`）展示。
6. **QC & Gatekeepers 区块**（`data-testid="inline-qc-session-card"`，仅当 `detail.qc_session || detail.worker_config?.qc` 存在时渲染）：
   - 顶部 2 列网格：`Model`、`Profile`、`Reasoning Effort`、`Model Provider`、`Harness`、`Sandbox`、`Permission`、`Max QC Rounds`、`Max Negotiation Rounds`、`Max Gatekeeper Reworks` + QC 运行态（`session_id`、`round`、`usage`）；
   - `Criteria` 列表（若 `criteria_masked` / `criteria_deferred` 显示对应徽标）；
   - `Gatekeepers` 列表：每条显示 `name`、`command.join(' ')`、`working_dir`、`timeout`、`expect_exit_code`、`require_clean_worktree`。
7. **Fallbacks 区块**（仅当 `fallbacks?.length` 存在时渲染）：
   - 每条显示 `name`、`on` 触发条件徽标、`target`、`max_reworks`、`artifacts`。
8. **Effective HCL 懒加载折叠区**（`<details data-testid="inline-raw-hcl-disclosure" @toggle="onToggleHcl">`）：
   - 默认关闭；仅在 `el.open === true` 且尚未加载当前 `(runId, nodeAddr)` 时调用 `getNodeHCL(props.runId, props.nodeAddr)`；
   - 用单调 `hclGen` 防竞态：切换 `(runId, nodeAddr)` 时递增 `hclGen`、重置 `hclText = ''`、`hclError = ''`、`hclLoaded = false` 并收起折叠区；
   - 渲染只读 `<pre class="hcl-code" data-testid="inline-raw-hcl-code">` 与 `Copy HCL` 按钮；若接口返回 422（节点无 HCL）则显示友好灰色提示而非红色报错。

### 5.3 升级 `web/src/components/NodeInlinePanel.vue`

1. **扩展 Tab 类型与标签栏**：
   - `type Tab = 'logs' | 'config' | 'diary' | 'actions'`（默认值仍为 `'logs'`）；
   - 在 `Logs` 按钮后新增：
     ```html
     <button
       type="button"
       role="tab"
       data-testid="inline-tab-config"
       :aria-selected="activeTab === 'config'"
       :class="{ active: activeTab === 'config' }"
       @click="activeTab = 'config'"
     >
       Config
     </button>
     ```
2. **新增顶部精简配置芯片行**（紧邻 `.inline-provenance` 下方，`.inline-tabs` 下方）：
   - 计算属性 `configChips`：
     - `model`: `detail.value?.worker_session?.model || detail.value?.worker_config?.model || ''`
     - `harness`: `detail.value?.worker_session?.harness || detail.value?.worker_config?.harness?.address || ''`
     - `sandbox`: `detail.value?.worker_session?.sandbox || detail.value?.worker_config?.sandbox?.address || ''`
   - 仅当至少存在 1 项时渲染 `<div v-if="configChips.length" class="inline-config-chips" data-testid="inline-config-chips">`；
   - 每枚芯片为 `<button type="button" class="config-chip" :data-testid="`inline-chip-${chip.key}`" :title="`${chip.label}: ${chip.value}`" @click="activeTab = 'config'">`；
   - 样式严格 `flex: 0 0 auto`、单行紧凑（`max-width: 136px; overflow: hidden; text-overflow: ellipsis; white-space: nowrap;`），绝不挤压 `.inline-panel-body` 滚动区高度。
3. **新增第 4 个 `<section v-show="activeTab === 'config'">`**：
   ```html
   <section
     v-show="activeTab === 'config'"
     class="inline-panel-body custom-scroll"
     data-testid="inline-panel-config"
   >
     <NodeConfigTab :run-id="runId" :node-addr="nodeAddr" :detail="detail" />
   </section>
   ```
   - 保持 `v-show` + `.inline-panel-body.custom-scroll`，完全遵守单滚动容器与 `min-height: 0` Flex 高度链契约。

---

## 6. 必测 TDD Red → Green 用例清单

### 6.1 后端单测
1. **`internal/actor/node/config_summary_test.go`**：
   - `TestGetState_WorkerConfigSummaryFromDispatch`：完整构造含 `Sandbox`（含 `Resources`/`Mounts`/`ContainerNesting`）、`Harness`（含 `EnvRefs` 与带敏感标记的 `Options`）、`ModelProvider`（含内联 `APIKey`、`BearerToken`、`Headers`）、`QC`（含 `Criteria` 与 `Gatekeepers`）、`Fallbacks`、`Tools`/`Skills`/`Retry` 的 `DispatchSpec`，断言：
     - 所有非敏感配置字段 100% 准确投影且 `Source == "dispatch"`；
     - JSON 序列化结果**绝不包含** `APIKey`、`BearerToken`、`Headers` 值或敏感 `Options` 明文，且 `HasInlineAPIKey == true`、`HeaderKeys` 仅含键名、敏感 `Options` 值为 `"[REDACTED]"`。
   - `TestGetState_WorkerConfigNilBeforeDispatch`：未 dispatch 节点 `WorkerConfig == nil`。
2. **`internal/server/node_config_test.go`**：
   - `TestGetNode_ReturnsWorkerConfigFromDispatch`：已调度节点直接透传 `NodeActor` 的 `WorkerConfig`（`source = "dispatch"`）并保留 `worker_session` / `qc_session` 运行态。
   - `TestGetNode_PendingNodeFallsBackToPlanStaticConfig`：构造真实 `.sofaplan` 归档（含 `sensitive = true` 变量插值、静态 `worker`、`sandbox`/`harness`/`model_provider`、`qc`）存入内存 `BlobStore`，`NodeActor` 未调度（`PENDING`），验证 `GET /api/v1/runs/{id}/nodes/worker.a` 返回 `worker_config.source == "plan"`、完整静态参数、回填的 `worker_session`/`qc_session`，且响应体绝不含敏感变量明文。
   - `TestGetNode_BoardProjectionSkipsPlanArchiveForPendingNode`：`?projection=board` 查询 `PENDING` 节点时 `BlobStore.Get` 零调用。
   - `TestGetNode_MissingPlanArchiveDegradesGracefully`：`PlanBlobKey` 缺失或损坏时仍返回 `200 OK`（不返回 `500`）。

### 6.2 前端 Vitest 单测与全量构建
1. **`web/src/components/NodeConfigTab.spec.ts`**：
   - 渲染完整 `worker_config` + `worker_session` + `qc_session`（含 token 用量、Sandbox/Harness/Provider 折叠明细、Tools/Skills、Prompt 脱敏/延迟态、Gatekeepers、Fallbacks）；
   - `source === 'plan'` 时展示 `Static plan · not dispatched yet` 徽标；
   - 验证挂载时 `getNodeHCL` **未被调用**；手动展开 `Effective HCL` 折叠区后调用一次 `getNodeHCL`，切换 `nodeAddr` 时重置并重新防竞态；
   - 节点无 `worker_config`（如 `merge`）时渲染温和空态而不报错。
2. **`web/src/components/NodeInlinePanel.spec.ts`**：
   - 渲染顶部 `inline-config-chips`（`model`、`harness`、`sandbox`）；
   - 点击任意配置芯片切换至 `Config` Tab 并展示 `inline-panel-config`；
   - 确认 4 个面板全部保持 `v-show`、默认激活 `Logs` Tab、不触发额外 `listDecisions` 或 `getNodeHCL` 请求；
   - 全量既有前端单测（`npm --prefix web run typecheck` + `npm --prefix web test -- --run`）100% 通过。
3. **最终验收命令**：
   - `gofmt -l .`（输出为空）
   - `go vet ./...`
   - `go test ./... -count=1`
   - `npm --prefix web run typecheck`
   - `npm --prefix web test -- --run`
   - `go run ./scripts/build-webui.go`
