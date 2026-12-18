# 分片 243：`nib/harness/verify` 阶段一静态协议审计器与本地双协议假大模型 SSE 服务

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [stateless-plugin-and-verified-turn-gate-design.md](./stateless-plugin-and-verified-turn-gate-design.md)。
> **所属阶段**：阶段 C（`nib/sdk/` 三语独立传声筒薄底座 SDK 与 `nib harness verify` 黑盒混沌体检）
> **前置依赖**：`239`、`240`。
> **工作量预算**：`C=3, B=2, L=0 (新建 nib/harness/verify 基础层), S=3, G=0 => SWU=8`（上限 `<=12`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  在 `nib/harness/verify` 构建第三方插件黑盒体检的基础引擎——**阶段一静态握手合规审计器**与**零 API 费用的本地双协议假大模型（Mock LLM）SSE 服务**（混沌剧本与 CLI 入口留待 `244`）：
  1. **阶段一：协议握手、工具表与生命周期静态审计（`static_audit.go`、`report.go`）**：
     - 通过真实 v2 `GRPCClientOpener` AutoMTLS 启动待测插件进程（兼容 Windows `.exe`/`.cmd` 与 POSIX 可执行文件解析）；
     - 严格审计：`GetCapabilities` 返回 `protocol_version == 2`、`builtin_tools` 非空、工具名去重后无碰撞、无 `TOOL_CATEGORY_UNSPECIFIED` 脏项；当 `supports_session_fork == false` 时传入非空 `fork_from_session_id` 必须返回 `ERROR_CATEGORY_UNSUPPORTED_CAPABILITY`（`422`）；空闲会话 `FlushRequest -> FlushAck` 在 `2s` 内原样回传 `flush_id`；`CloseSession` + `Close` 后子进程干净退出无残留；
  2. **本地 `127.0.0.1:0` 双协议剧本化假大模型 SSE 服务（`mock_llm_server.go`）**：
     - 同时实现 **OpenAI Responses API (`/v1/responses`) / Chat Completions (`/v1/chat/completions`) SSE** 与 **Anthropic Messages API (`/v1/messages`) SSE**；
     - 支持按回合步序（Step 1, Step 2, ...）注入确定性工具调用批次（含单步并发多 `tool_use`/`function_call`、流式思维链/文本块与最终回复），并记录插件发来的每一轮请求供断言核查。
- **严禁触碰的禁区**：
  - `nib/harness/verify` 严禁导入 `sofa/internal/...` 或任何外部收费 SDK（纯 Go 标准库 `net/http/httptest` / `net.Listen("tcp", "127.0.0.1:0")` 实现，铁律 2）；
  - 本片不挂载 CLI 命令或编写 4 大混沌剧本（留待 `244` 控制单分片体量）。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Create | `nib/harness/verify/report.go` | 结构化体检报告 `Report`、`CheckResult`、失败定位建议与文本/JSON 格式化器 |
| Create | `nib/harness/verify/static_audit.go` | 跨平台可执行路径解析（含 Windows `.cmd`）与阶段一握手/工具表/fork 错误码/空闲 `Flush`/退出审计 |
| Create | `nib/harness/verify/mock_llm_server.go` | 本地 `127.0.0.1:0` OpenAI Responses/Chat SSE + Anthropic Messages SSE 双协议剧本驱动假大模型服务 |
| Create | `nib/harness/verify/static_audit_test.go` | 用基于 `nib/sdk/go` 的内存/子进程合规桩与 3 类违规桩（缺工具表/重名/不回 `FlushAck`）验证正反检出 |
| Create | `nib/harness/verify/mock_llm_server_test.go` | 验证双协议 SSE 流格式（含同批双并发工具块与多步续传）符合标准 OpenAI/Anthropic 客户端解析要求 |

---

## 3. 核心契约与验收标准

1. **违规插件 100% 精确报错**：在 `static_audit_test.go` 中注入① `protocol_version = 1`、② `builtin_tools` 含 `UNSPECIFIED`、③ 丢弃 `FlushRequest` 超时的三个坏桩，断言 `RunStaticAudit` 返回对应失败码与可读修复提示，且超时后子进程被强制清理零泄漏。
2. **双协议 SSE 标准兼容**：`mock_llm_server_test.go` 分别请求 `/v1/responses`、`/v1/chat/completions` 与 `/v1/messages`，精确校验 SSE `event:` / `data:` 帧序列与 `content_block_start` / `response.output_item.added` 负载完整合法。
3. **质量门禁**：所有函数 `funlen <= 80`、`gocognit <= 30`；`go run ./cmd/nibboundary ./nib/...`、`go test -race ./nib/harness/verify/...` 与 `go run ./scripts/check-go-quality.go` 全绿。
