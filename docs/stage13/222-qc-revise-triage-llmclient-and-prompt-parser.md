# 分片 222：零容器轻量 `internal/llmclient`（多 Provider + `llmproxy` UDS）与 Triage 提示词/解析器

> **关联 Issue**：[#127](https://github.com/lonegunmanb/sofa/issues/127)（基于 Critic 终审通过的 Design Revision v2）
> **所属阶段**：Stage 13 阶段 I（QC 可靠性与可观测性增强，编号避开 Stage 14 `232`–`252`）
> **前置依赖**：`221`
> **工作量预算**：`C=3, B=2, L=3, S=2, G=1 => SWU=11`（上限 `<=12`）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  构建零容器、零工具、非流式、0 重试的单轮纯文本 LLM 调用客户端 `internal/llmclient` 及宿主机 `revise_triage` 提示词构造器与保守 JSON 解析器（**不改动 `QCLedger` 状态转换或 `run_phases.go` 钩子**，留给 `223`）：
  1. 新建极简 `internal/llmclient`：支持 `sofa` 现有的全部 3 类 `model_provider` 协议——`openai`（`responses` 与 `completions`）、`azure` 与 `anthropic`；
     - **Azure URL**：必须通过 `url.Parse` 分离 `Path` 与 `RawQuery`（保留 `?api-version=...` 等查询参数），严禁字符串裸拼破坏 query；
     - **Anthropic `/v1` 去重**：检查 `strings.TrimRight(parsed.Path, "/")`，若已以 `/v1` 结尾则拼 `/messages`，否则拼 `/v1/messages`（杜绝 `/v1/v1/messages` 404）；
     - **OpenAI `completions` token 上限确定性规则**：当 `reasoning_effort != ""` 或模型匹配推理系列（`o1*`/`o3*`/`o4*`/`gpt-5*`）时发 `max_completion_tokens`，其余情况发 `max_tokens`；请求体使用 `json_object` 格式时确保 prompt 显式包含 `"JSON"` 字样防 HTTP 400；
     - **安全硬约束**：禁止 HTTP 重定向（`CheckRedirect` 返回 `http.ErrUseLastResponse`）、响应体硬上限 `1 MiB`（`io.LimitReader`）、错误日志与返回错误信息必须经 `nib/redact.Redactor` 脱敏，严禁泄漏 API Key / Bearer Token / Authorization Header。
  2. **双传输通路（直连代理 + `llmproxy` UDS 多 Host 路由）**：
     - 在 `internal/worker/runner/types.go` 的 `WorkerRunnerDeps` 新增可选字段 `LLMProxy *ReviseTriageProxyConfig`（仅含 `SocketPath`、`VirtualToken`，**刻意不携带 `PrimaryUpstreamHost`**，杜绝误路由到错误上游）；在 `internal/worker/runner/sofa_worker_executor.go` (`prepareRun`) 中从 `describeLLMProxy(rt.LLMProxy())` 透传；
     - **凭据门控路由**：仅当 `deps.LLMProxy != nil && deps.LLMProxy.SocketPath != ""` 且 triage provider 解析出的凭据等于 `deps.LLMProxy.VirtualToken` 时走 UDS：解析 triage 有效 `provider.Endpoint` 的 `parsed.Host` 构造 `llmproxy.Endpoint`，调用 `ep.NewHTTPClient()` 与 `ep.NewRequest(ctx, "POST", requestPath, body)`，**且 `requestPath` 必须完整保留 `parsed.Path` 前缀与 `parsed.RawQuery`**；
     - 当使用内联 `api_key`/`bearer_token` 或无 `llmproxy` 时走宿主机直连 HTTP(S)，代理优先级：`HTTPS_PROXY`/`HTTP_PROXY`/`NO_PROXY` → `SOFA_PROXY_URL`/`SOFA_NO_PROXY`（经 `lookupEnv`）→ `http.ProxyFromEnvironment`。
  3. **纯文本提示词与保守解析器（`internal/worker/runner/revise_triage.go`）**：
     - 定义窄接口 `ReviseTriageCompleter`（挂在 `WorkerRunnerDeps`，便于单测注入 stub）；
     - 输入严格限定为 5 份带上限裁剪的纯文本并统一包裹在独立 XML 围栏中：`<untrusted_task_goal>`（8 KiB）、`<untrusted_qc_prompt>`（4 KiB，非空时）、`<untrusted_qc_criteria>`（4 KiB，按 key 排序）、`<untrusted_gatekeeper_summary>`（8 KiB）、`<untrusted_qc_issues>`（24 KiB，含 `id`/`criterion`/`code`/`message`/`path`/`evidence`/`realistic_trigger`），统一执行不区分大小写的 `(?i)</untrusted_` → `&lt;/untrusted_` 闭合标签转义防 prompt injection；
     - 严格保守 JSON 解析器：仅接受 `decision ∈ {"keep_blocker", "downgrade_to_nit"}`；任何缺失/未知 `issue_id`、空 `rationale`（对 `downgrade_to_nit` 必填）、畸形 JSON 或多出字段一律拒绝/保守按 `keep_blocker` 处理。
- **严禁触碰的禁区**：
  - 严禁修改 `nib/actor/*`、`internal/actor/*`、`nib/session/*`、`internal/session/*`、`internal/server/*`、`internal/mcpserver/*` 或 `web/*`；
  - 严禁为 `internal/llmclient` 添加流式解析、内置重试循环或工具调用框架（保持最小单轮实现，满足 `funlen <= 80`、`gocognit <= 30`）。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 精确修改范围 |
| :---: | :--- | :--- |
| Add | `internal/llmclient/client.go`、`internal/llmclient/openai.go`、`internal/llmclient/anthropic.go` | 轻量单轮纯文本 LLM 客户端（OpenAI responses/completions、Azure query 保真、Anthropic `/v1` 去重、UDS `llmproxy` 多 Host + 完整 `Path`/`RawQuery` 透传、直连代理、禁重定向、1 MiB 限流与脱敏） |
| Add | `internal/llmclient/client_test.go` | 覆盖 4 种 wire format、Azure `?api-version=`、Anthropic `/v1` 去重、OpenAI `max_completion_tokens`/`max_tokens`、UDS 多 Host 路由、禁重定向、1 MiB 截断与密钥脱敏 |
| Modify | `internal/worker/runner/types.go`、`internal/worker/runner/sofa_worker_executor.go` | `WorkerRunnerDeps` 新增 `LLMProxy *ReviseTriageProxyConfig` 与 `ReviseTriage ReviseTriageCompleter`；`prepareRun` 透传 `SocketPath`/`VirtualToken` |
| Add | `internal/worker/runner/revise_triage.go`、`internal/worker/runner/revise_triage_test.go` | `BuildReviseTriagePrompt`（5 段围栏 + 大小写不敏感 `</untrusted_` 转义 + `"JSON"` 显式要求）、`ParseReviseTriageResponse`（严格保守校验）及 `newDefaultReviseTriageCompleter` |

---

## 3. 核心契约与验收标准

1. `internal/llmclient` 对 4 种 provider 协议、Azure query 保留、Anthropic `/v1` 去重、UDS 多 Host + 完整 `Path`/`RawQuery` 路由、302 重定向拒绝、>1 MiB 响应拒绝与错误脱敏全部有 `httptest` 实测覆盖。
2. 5 份不可信输入中的 `</UNTRUSTED_QC_ISSUES>`、`</untrusted_gatekeeper_summary>` 等混合大小写注入载荷均被转义，无法逃逸出围栏。
3. 畸形 JSON、未知 `issue_id`、缺少 `rationale` 的 `downgrade_to_nit` 均被解析器拒绝或保守回退为 `keep_blocker`。
4. `CGO_ENABLED=0 go test -race -count=1 ./internal/llmclient/... ./internal/worker/runner/...`、`golangci-lint`、`deadcode` 与 `go run ./scripts/check-go-quality.go` 全绿（注意在生产路径中确保新函数有真实接线或待 `223` 消费；若 `deadcode` 扫描发现未调用函数，可在 `WorkerRunner` 构造默认值时接线 `newDefaultReviseTriageCompleter`，保持 `deadcode` 0 告警）。
