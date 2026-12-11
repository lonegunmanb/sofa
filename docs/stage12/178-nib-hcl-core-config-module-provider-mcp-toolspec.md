# 分片 178：通用 HCL 底座（`config` / `module` / `variableschema` / `provider` / `mcp` / `tool/gotool` / `tool/spec`）下沉

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [nib-substrate-extraction-design.md](./nib-substrate-extraction-design.md)。
> **前置依赖**：`177`。

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. 将 `sofa` 与 `r42` 1:1 共用的 HCL 解析、模块安装、变量 Schema、模型提供方、MCP 服务器与类型化工具声明层迁入 `nib/`：
     - `internal/config` → `nib/config`（支持通过 `brand.Config` 指定配置后缀、`.vars` 文件名与环境变量前缀）
     - `internal/module` → `nib/module`
     - `internal/variableschema` → `nib/variableschema`
     - `internal/provider` → `nib/provider`
     - `internal/mcp` & `internal/mcp/spec` → `nib/mcp` & `nib/mcp/spec`
     - `internal/tool/gotool` & `internal/tool/spec` → `nib/tool/gotool` & `nib/tool/spec`
  2. 原 `internal/` 对应包保留过渡 type alias 与转发（默认使用 `brand.DefaultSofa()` 保持 100% 向后兼容）。
- **严禁触碰的禁区**：
  - 严禁修改任何 HCL 块字段名、错误文案或 `golden` 注册语义；
  - 严禁把 `internal/module/spec`（引用 `worker/spec`）或 `internal/planner`（引用 `sofa` 全套块）提前迁入本片。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Create | `nib/config/*.go`、`nib/module/*.go`、`nib/variableschema/*.go` | 迁移配置加载、模块拉取、根变量 Schema 及单测 |
| Create | `nib/provider/*.go`、`nib/mcp/*.go`、`nib/mcp/spec/*.go` | 迁移 `model_provider`、`mcp_server` 及单测 |
| Create | `nib/tool/gotool/*.go`、`nib/tool/spec/*.go` | 迁移 `go_tool` / `external_tool` 静态 Schema 及单测 |
| Modify | 上述 7 个原 `internal/` 包 | 保留过渡 type alias 与转发函数 |

---

## 3. 核心契约与验收标准

1. `nib/config` 允许调用方传入 `brand.Config`（例如 `r42` 传入 `*.r42.hcl` / `R42_VAR_`），不传时默认兼容 `sofa`。
2. `nib/provider`、`nib/mcp/spec`、`nib/tool/spec` 均可在 `r42` 中直接注册到 `golden`，不依赖任何 `sofa` 专属块。
3. 门禁验收：`go run scripts/check-go-quality.go` 全绿，且 `nibboundary ./nib/...` 零告警。
