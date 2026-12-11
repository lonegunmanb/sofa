# 分片 191：`nib/server` 与 `nib/mcpserver` 控制面外壳下沉 + 过渡别名清理

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [nib-substrate-extraction-design.md](./nib-substrate-extraction-design.md)。
> **前置依赖**：`190`。

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. 抽离通用控制面 HTTP/WebSocket 外壳至 `nib/server`：
     - 通用 Run/Node/Decision/Artifact/Workers/Sidecar-Ask REST 路由、生成式 `singleflight` `CachingBackend`、`WSHub`（含 `?topics=` 过滤与流式背压）、`ArtifactPreviewCSP` 安全隔离与 `StopPublic` 优雅退出；
     - 提供 `RouterExtension` 回调，供 `sofa` 在 `internal/server` 挂载软件工程专属端点（`/diverge`、`/hcl`、`/fork` 等）；
  2. 抽离通用 MCP Streamable HTTP 服务端与 SEP-3415 事件流/Webhook 分发至 `nib/mcpserver`（支持通过 `brand.Config` 自定义工具名前缀与事件主题，供领域层注册额外 MCP 工具）；
  3. 系统性清理 `175`–`190` 期间留在 `internal/` 中已不再需要的纯转发过渡 type alias（将 `sofa/internal/*` 与 `cmd/*` 的 import 直接更新为 `github.com/lonegunmanb/sofa/nib/...`）。
- **严禁触碰的禁区**：
  - 严禁修改 `web/**`；
  - 严禁改变任何既有 REST URL、HTTP 状态码、JSON 字段名、WebSocket 事件格式或 MCP 工具名/参数契约。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Create | `nib/server/*.go`、`nib/mcpserver/*.go` | 迁移通用 REST/WS/CachingBackend/Decision/MCP/SEP-3415/Webhook 外壳与单测 |
| Modify | `internal/server/`、`internal/mcpserver/` | 仅保留 `sofa` 专属路由扩展与 MCP 扩展工具装配 |
| Modify / Delete | `internal/**`、`cmd/**` | 将已完全迁入 `nib/` 的纯过渡 alias 包替换清理，调用方直连 `nib/...` |

---

## 3. 核心契约与验收标准

1. `nib/server` 与 `nib/mcpserver` 通过 `nibboundary ./nib/...` 零告警。
2. `sofa` 全部 REST/WS/MCP/Webhook/Decision/Sidecar-Ask 集成测试与 `cmd/sofa` 端到端测试 100% 通过。
3. 门禁验收：`go run scripts/check-go-quality.go` 全绿。
