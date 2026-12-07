# 分片 132：主仓只读门禁大小写兼容、四插件本地安装器、容器/Host 双模集成测试与契约对齐

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md)、[codex-and-claude-harness-plugins-design.md](./codex-and-claude-harness-plugins-design.md) 以及分片 `130`、`131`。
> **前置依赖**：`130`（`sofa-harness-codex`）、`131`（`sofa-harness-claude`）。

---

## 1. 目标与严格边界

在分片 `130` 与 `131` 完成各自独立插件模块孵化与离线单测的基础上，本分片完成主仓会话门禁只读工具名兼容、四插件统一本地安装器、真实容器与 `HostEngine` 端到端验收及顶层契约文档对齐：

1. **主仓 `internal/session/gates.go` 3 行大小写不敏感归一化**：修复 `isReadOnlyBuiltInTool` 仅匹配小写名导致 Claude Code 内置大写只读工具（`"Read"`、`"Grep"`、`"Glob"`、`"LS"`、`"NotebookRead"`）在人类看板插话确认期（Gate 1：`mustPauseForHuman == true`）被误判为写操作锁死的问题（**严禁触碰 `internal/actor/*` 控制面代码**）；
2. **向后兼容扩展 `scripts/install-local-plugins.go`**：完整保留既有 `-skip-agy-sdk` 等全部存量标志，统一支持 **`copilot`、`agy`、`codex`、`claude` 四款外部插件**的容器包构建与 `-host` 宿主机原生启动器安装；
3. **新增 Tier 2 真实容器（区分 `alpine` musl 与 `golang:1.27` glibc）与 Host 双模集成测试（`//go:build integration`）**：实证检验 `codex` 与 `claude`（含真实 `sdk_backend` + `127.0.0.1` 反向代理对接本地模拟 Anthropic SSE 端点！）的全链路闭环、容器无凭据 `401` 硬门禁与 `runtime = "host"` 本机凭据放行；
4. 同步更新 [docs/hcl-contract.md](../hcl-contract.md) 与 [docs/harness-plugin-contract.md](../harness-plugin-contract.md)（明确 `sofa-harness-claude` 容器 `glibc >= 2.28` 镜像要求及单机多 Worker 共享本机 OAuth `refresh_token` 轮换竞态边界）。

---

## 2. 精确修改与新增文件清单

| 操作 | 相对路径 | 职责说明 |
| :---: | :--- | :--- |
| Modify | `internal/session/gates.go` | `isReadOnlyBuiltInTool` 使用 `strings.ToLower(strings.TrimSpace(toolName))` 并补齐 `"read"`、`"notebookread"` |
| Modify | `internal/session/gates_test.go` | 新增 Gate 1（`mustPauseForHuman`）下 `"Read"`/`"Grep"`/`"Glob"`/`"LS"`/`"NotebookRead"` 放行且 `"Write"`/`"Edit"`/`"Bash"` 阻断的单测 |
| Modify | `scripts/install-local-plugins.go` | 保留 `-skip-agy-sdk`；扩展 `-only` 支持 `copilot`/`agy`/`codex`/`claude`（单值或逗号分隔），新增 `-codex-linux-bin`、`-codex-src`、`-skip-claude-sdk` 与 `-host` 安装分支 |
| Modify | `examples/examples_test.go`（或新增 `scripts/install_local_plugins_test.go`） | 验证 `-host -only codex`、`-host -only claude` 与 `-skip-agy-sdk` 参数兼容性及常规无符号链接入口校验 |
| Create | `internal/worker/runner/codex_plugin_integration_test.go` | `//go:build integration`：Podman 容器 + `HostEngine` 双模全流程、P3 `config.toml` 反污染与本机凭据隔离门禁联调测试 |
| Create | `internal/worker/runner/claude_plugin_integration_test.go` | `//go:build integration`：基于 `docker.io/library/golang:1.27`（glibc）容器 + `HostEngine` 双模、本地模拟 `/v1/messages` SSE 代理链路与本机凭据门禁联调测试 |
| Modify | `docs/hcl-contract.md` | 补充 `harness "codex"` / `harness "claude"` 声明、`glibc >= 2.28` 容器镜像要求及单机多 Worker OAuth `refresh_token` 竞态提示 |
| Modify | `docs/harness-plugin-contract.md` | 在 §6 映射表与 §7 同仓孵化目录树中补齐 `sofa-harness-codex` 与 `sofa-harness-claude` |

---

## 3. 保姆级实现细则

### 3.1 `internal/session/gates.go` 只读内置工具归一化
将 `isReadOnlyBuiltInTool`（位于 `internal/session/gates.go:760`）更新为：
```go
func isReadOnlyBuiltInTool(toolName string) bool {
	switch strings.ToLower(strings.TrimSpace(toolName)) {
	case "view", "read", "read_file", "notebookread", "grep", "grep_search", "glob", "glob_files", "list_dir", "find_by_name", "ls", "search":
		return true
	default:
		return false
	}
}
```
确保插件向宿主机上报原始工具名 `"Read"`、`"Grep"`、`"Glob"`、`"LS"`、`"NotebookRead"` 时，既不破坏 HCL `tool_call_quota` 键名与 WebUI 事件展示，又能在人工确认期正常阅读代码回答问题。

### 3.2 `scripts/install-local-plugins.go` 四插件向后兼容扩展
1. **严格保留存量命令行契约**：
   - 原有 `-skip-agy-sdk`、`-copilot-linux-bin`、`-copilot-src`、`-plugin-dir`、`-host`、`-os`、`-arch`、`-runtime-bin`、`-cache-dir`、`-print-target` 名称与行为 **100% 保持不变**；
   - `-only`：为空时安装全部四款插件（`copilot`, `agy`, `codex`, `claude`）；非空时按逗号切分校验每个元素属于 `{copilot, agy, codex, claude}`；
   - 新增 `-codex-linux-bin` 与 `-codex-src`（互斥，透传给 `plugins/sofa-harness-codex/scripts/build-bundle.go`），新增 `-skip-claude-sdk`（透传 `--skip-sdk` 给 `plugins/sofa-harness-claude/scripts/build_linux_bundle.py`）。
2. **`buildAndInstallCodex` 与 `buildAndInstallClaude`（双端 100% 自包含免预装 CLI）**：
   - 抽取通用辅助函数 `prepareIsolatedGoPluginModFiles(repoRoot, pluginModuleDir, stageParent)` 供 `copilot` 与 `codex` 共用：`codex` 在容器与 `-host` 下均自动打包官方静态 `bin/codex[.exe]`，无需本机预装 `codex`；
   - `buildAndInstallClaude` 在容器与 `-host` 下均调用 `plugins/sofa-harness-claude/scripts/build_linux_bundle.py --os <targetOS> --arch <arch> --out <stageParent> [--skip-sdk]` 产出含独立 CPython 3.12 与 `claude_agent_sdk/_bundled/claude[.exe]` 的自包含目录（Windows 入口为无符号链接常规文件 `sofa-harness-claude.cmd`，Unix 为 `0755` `sofa-harness-claude`），使宿主机与容器均**无需预先安装全局 `claude` CLI 或 Python 环境**。

### 3.3 Tier 2 容器与 Host 双模集成测试细则（`//go:build integration`）

1. **`internal/worker/runner/codex_plugin_integration_test.go`**：
   - 使用 `-only codex -codex-src plugins/sofa-harness-codex/scripts/testdata/fakecodex` 构建 Linux 容器包（静态二进制兼容 `alpine:latest` 与 `golang:1.27`）与 `-host` 本机包；
   - **用例 1（容器沙箱 + `model_provider "openai"` 全链路）**：在真实 Podman 容器中验证 `wire_api = "responses"`、外部 MCP 独立命名空间桥接、Work（写受控文件 + 产出 `artifact` + `sofa_checkpoint`）→ 容器 `gatekeeper` → 只读 `QC` 全流程；同时断言传入 `wire_api = "completions"` 在 `OpenSession` 立即以 `400` 失败；
   - **用例 2（容器沙箱无凭据阻断与防 `options` 绕过）**：在容器沙箱下声明 `model_provider = null`（甚至故意传入 `options = { _test_runtime_mode = "host" }`），断言 `WorkerRunner` 必定以 `401 AUTHENTICATION` 立即失败；
   - **用例 3（`runtime = "host"` 原生 `CODEX_HOME` 免配复用与野生配置反污染）**：构造隔离测试 `HOME`/`USERPROFILE`，写入 `<HOME>/.codex/auth.json` 及带野生 `[mcp_servers.rogue]` 的 `<HOME>/.codex/config.toml`，声明 `sandbox { runtime = "host" }` + `model_provider = null`，断言插件保持原 `CODEX_HOME`、通过 `-c mcp_servers.rogue.enabled=false` 屏蔽野生 MCP、跑通 Work + `HostEngine` `gatekeeper` + Host 浅克隆只读 `QC`，且 `<HOME>/.codex/config.toml` 字节级零改动！
2. **`internal/worker/runner/claude_plugin_integration_test.go`**：
   - **硬性指定 glibc 容器镜像**：参照 `agy_plugin_integration_test.go:30`，显式声明 **`const claudeIntegrationImage = "docker.io/library/golang:1.27"`**（严禁使用 `alpine:latest` musl 镜像，因 `cpython-*-gnu` 与 `manylinux_2_28` `_bundled/claude` 动态链接 glibc >= 2.28）；
   - **用例 1（容器 `root` 沙箱 + `model_provider "anthropic"` 全链路）**：在真实 `golang:1.27` Podman 容器（默认 `uid=0` `root`）中绑定自定义 `endpoint` + `bearer_token` + `headers` 跑通 Work → `gatekeeper` → 只读 `QC` 全流程，并在测试中校验已打包的 `_bundled/claude`（未传 `--skip-sdk` 分支或宿主轮次）具备 `0755` 执行权限；
   - **用例 2（真实 `proxy.py` + 模拟 `/v1/messages` SSE 联调校验）**：在宿主机启动 `httptest.Server` 模拟 Anthropic `/v1/messages` SSE 端点，断言请求头精确携带注入的 `Authorization: Bearer` / `x-api-key` 与自定义 `headers`（而非 `sofa-loopback`），避免全程被 `fake_scripted` 架空；
   - **用例 3（容器无凭据 `401` 阻断 vs `runtime = "host"` 本机 `~/.claude` 凭据放行）**：验证容器下 `model_provider = null`（含传入恶意 `_test_runtime_mode = "host"`）必返 `401`；而在 `runtime = "host"` 下构造 `<HOME>/.claude/.credentials.json` 后成功放行跑通 Work + `gatekeeper` + 只读 `QC`。

### 3.4 顶层契约文档更新要点
- 在 `docs/hcl-contract.md` 与 `docs/harness-plugin-contract.md` 中：
  1. 明确列出 `sofa-harness-claude` 容器沙箱要求基础镜像具备 **`glibc >= 2.28`**（如 Debian Bookworm / Ubuntu 22.04+ / `golang:1.27`，不支持 Alpine `musl`）；
  2. 明确警示：`runtime = "host"` 本机 OAuth 免配模式面向单机开发调试；若同一宿主机启动多个并发 Worker 共享同一本机 OAuth 登录态，上游 `refresh_token` 轮换可能引发并发刷新竞态，多并发集群应绑定 `model_provider` API Key / 网关 Token。

---

## 4. 必测验收命令清单

```powershell
# 1. 主仓格式、静态检查与全量 Tier 1 单元测试（含 session/gates_test.go 与安装器单测）
gofmt -s -w .
go vet ./...
go test ./... -count=1

# 2. 两个新插件独立测试套件全绿
Push-Location plugins/sofa-harness-codex; go test ./... -count=1; Pop-Location
Push-Location plugins/sofa-harness-claude; uv run pytest -v; Pop-Location

# 3. Tier 2 真实容器（golang:1.27 glibc）与 Host 双模端到端联调
go test -tags=integration ./internal/worker/runner -run "Test(Codex|Claude)Plugin" -count=1 -v
```
