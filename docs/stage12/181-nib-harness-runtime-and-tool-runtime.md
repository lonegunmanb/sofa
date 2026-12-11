# 分片 181：`nib/harness/runtime` 与 `nib/tool/runtime` 下沉

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [nib-substrate-extraction-design.md](./nib-substrate-extraction-design.md)。
> **前置依赖**：`178`、`180`。

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. 将 `internal/harness/runtime` 迁入 `nib/harness/runtime`（`hashicorp/go-plugin` gRPC 双向流客户端、AutoMTLS、容器/宿主插件启动、`IsUnsupportedCapability`/`IsSessionNotFound` 错误判定）；
  2. 将 `internal/tool/runtime` 迁入 `nib/tool/runtime`（`go_tool` 临时编译缓存、`external_tool` 进程执行、Out-of-Band `SOFA_TOOL_RESULT_PATH` IPC 读写、`os.OpenRoot`/`O_NOFOLLOW` 安全守卫、流式 stdio 滑窗脱敏）；
  3. 原 `internal/harness/runtime` 与 `internal/tool/runtime` 保留过渡 type alias 与转发。
- **严禁触碰的禁区**：
  - 严禁修改 `proto/sofa/harness/v1/harness.proto`、`pkg/harnessplugin/**` 或 `plugins/**`；
  - 严禁削弱任何 Out-of-Band IPC 4 MiB 上限、symlink/FIFO/hardlink 防护或环境变量保留规则。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Create | `nib/harness/runtime/*.go` | 迁移 Harness gRPC 客户端、连接器与单测（依赖 `pkg/harnessplugin`、`nib/sandbox/runtime`、`nib/provider`、`nib/mcp`） |
| Create | `nib/tool/runtime/*.go` | 迁移工具执行引擎、Out-of-Band IPC 与单测（依赖 `nib/config`、`nib/plan`、`nib/redact`、`nib/sandbox/runtime`、`nib/tool/*`） |
| Modify | `internal/harness/runtime/`、`internal/tool/runtime/` | 保留过渡 type alias 与转发 |

---

## 3. 核心契约与验收标准

1. `nib/harness/runtime` 与 `nib/tool/runtime` 零 `sofa/internal/...` 依赖。
2. 4 个外部插件的协议兼容与 `tool/runtime` Out-of-Band IPC / 流式脱敏测试 100% 通过。
3. 门禁验收：`go run scripts/check-go-quality.go` 全绿，且 `nibboundary ./nib/...` 零告警。
