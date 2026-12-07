# 分片 132：四插件本地安装器扩展、容器/Host 双模集成测试与契约文档对齐

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md)、[codex-and-claude-harness-plugins-design.md](./codex-and-claude-harness-plugins-design.md) 以及分片 `130`、`131`。
> **前置依赖**：`130`（`sofa-harness-codex`）、`131`（`sofa-harness-claude`）。

---

## 1. 目标与严格边界

在分片 `130` 与 `131` 完成各自独立插件仓库孵化与离线单测的基础上，本分片打通开发态一键安装、真实 `WorkerRunner` 跨进程/跨容器全链路验收与顶层契约文档对齐：

1. 扩展 `scripts/install-local-plugins.go`，统一支持 **`copilot`、`agy`、`codex`、`claude` 四款外部插件**的容器包构建（Linux `amd64`/`arm64`）与 `-host` 宿主机原生启动器安装（`linux`/`darwin`/`windows`）；
2. 新增主仓 Tier 1 安装器测试与 Tier 2 真实端到端集成测试（`//go:build integration`），在真实 `WorkerRunner`（含 Podman 容器沙箱与 `HostEngine` 宿主沙箱）上验证：
   - `codex` 与 `claude` 的 `AutoMTLS` 握手、代码修改、`artifact` 产出、`sofa_checkpoint`、`gatekeeper` 与只读 `QC` 全闭环；
   - **安全不变量实证断言**：`model_provider = null` 且无 API Key 时，在容器沙箱中必定以 `401 AUTHENTICATION` 快速失败，而在 `runtime = "host"` 下成功读取模拟本机 `~/.codex` / `~/.claude` 登录凭据跑通全流程；绑定自定义 Endpoint `model_provider` 时在容器与 Host 下均准确路由；
3. 同步更新 [docs/hcl-contract.md](../hcl-contract.md) 与 [docs/harness-plugin-contract.md](../harness-plugin-contract.md) 中的插件矩阵说明与 HCL 示例（**零修改 `internal/actor/*` 等任何控制面代码**）。

---

## 2. 精确修改与新增文件清单

| 操作 | 相对路径 | 职责说明 |
| :---: | :--- | :--- |
| Modify | `scripts/install-local-plugins.go` | 支持 `-only` 过滤 `copilot`/`agy`/`codex`/`claude`（支持逗号分隔如 `-only codex,claude`），新增 `-codex-linux-bin`、`-codex-src`、`-skip-claude-sdk` 与 `-host` 安装分支 |
| Modify | `examples/examples_test.go`（或新增 `scripts/install_local_plugins_test.go`） | 验证 `-host -only codex` 与 `-host -only claude` 安装产物通过 `installer.Prepare` 校验（常规文件、零符号链接） |
| Create | `internal/worker/runner/codex_plugin_integration_test.go` | `//go:build integration`：Podman 容器 + `HostEngine` 双模全流程与本机凭据隔离门禁联调测试 |
| Create | `internal/worker/runner/claude_plugin_integration_test.go` | `//go:build integration`：Podman 容器 + `HostEngine` 双模全流程、自定义 Anthropic Endpoint 与本机凭据隔离门禁联调测试 |
| Modify | `docs/hcl-contract.md` | 在 `harness "<name>"` 章节补充 `harness "codex"` 与 `harness "claude"` 的声明范式与 `runtime = "host"` 凭据边界说明 |
| Modify | `docs/harness-plugin-contract.md` | 在 §6 映射表与 §7 同仓孵化目录树中补齐 `sofa-harness-codex` 与 `sofa-harness-claude` |

---

## 3. 保姆级实现细则

### 3.1 `scripts/install-local-plugins.go` 四插件扩展细则
1. **命令行参数向后兼容扩展**：
   - `-only`：为空时安装全部四款插件（`copilot`, `agy`, `codex`, `claude`）；非空时支持单个名称或逗号分隔列表（如 `-only codex`、`-only codex,claude`），遇到未知名称报错 `unsupported -only %q: expected comma-separated values from {copilot, agy, codex, claude} or empty`；
   - 新增 `-codex-linux-bin` 与 `-codex-src`（互斥，语义与 `-copilot-linux-bin` / `-copilot-src` 1:1 对齐，透传给 `plugins/sofa-harness-codex/scripts/build-bundle.go`）；
   - 新增 `-skip-claude-sdk`（透传 `--skip-sdk` 给 `plugins/sofa-harness-claude/scripts/build_linux_bundle.py`，供轻量 `fake_scripted` 容器联调快速构建）。
2. **`buildAndInstallCodex`**：
   - 复用 `prepareIsolatedGoPluginModFiles(repoRoot, codexModuleDir, stageParent)`（可将原 `prepareIsolatedCopilotModFiles` 泛化为通用辅助函数，消除重复代码）；
   - 调用 `plugins/sofa-harness-codex/scripts/build-bundle.go` 输出至 `<plugin-dir>/sofa-harness-codex/<os>_<arch>/sofa-harness-codex[.exe]`（及可选 `bin/codex[.exe]`），执行 `atomicReplaceDir` 与 `verifyRegularEntrypoint`。
3. **`buildAndInstallClaude`**：
   - 与 `buildAndInstallAgy` 共用通用 Python 插件安装骨架：
     - 当 `hostMode == true` 时：生成无符号链接的宿主机启动脚本（Windows 为 `sofa-harness-claude.cmd`，Unix 为 `0755` `sofa-harness-claude` POSIX 脚本），设置 `PYTHONPATH` 指向 `plugins/sofa-harness-claude/src` 与 `src/sofa_harness_claude/proto`，按 `.venv` → `uv run --project` → 系统 `python` 优先级执行 `-m sofa_harness_claude`；
     - 当 `hostMode == false`（`linux/amd64` 或 `linux/arm64`）时：执行 `plugins/sofa-harness-claude/scripts/build_linux_bundle.py --out <stageParent> --arch <arch> [--skip-sdk]`，原子替换 `<plugin-dir>/sofa-harness-claude/linux_<arch>/`。

### 3.2 Tier 2 容器与 Host 双模集成测试细则（`//go:build integration`）

1. **`internal/worker/runner/codex_plugin_integration_test.go`**：
   - 使用 `install-local-plugins.go -only codex -codex-src plugins/sofa-harness-codex/scripts/testdata/fakecodex` 分别构建 Linux 容器包与 `-host` 本机包；
   - **用例 1（容器沙箱 + 自定义 `model_provider "openai"` 全链路）**：启动本机 `httptest.Server`（或由 `fakecodex` 校验 `config.toml` 中的 `base_url`、`http_headers` 与 `SOFA_CODEX_PROVIDER_KEY` 及 `shell_environment_policy`），在真实 Podman 容器中跑通 Work（写受控文件 + 产出 `artifact` + `sofa_checkpoint`）→ 容器 `gatekeeper` → 只读 `QC`（`permission_mode == "read_only"` 拒绝写操作 + `sofa_qc_submit_verdict("pass")`）；
   - **用例 2（容器沙箱无凭据阻断门禁）**：在容器沙箱下声明 `model_provider = null` 且不传 `OPENAI_API_KEY`，断言 `WorkerRunner` 立即因 `401 AUTHENTICATION` 失败终止；
   - **用例 3（`runtime = "host"` 本机免配凭据复用）**：构造隔离测试 `HOME`/`USERPROFILE` 并写入模拟 `<HOME>/.codex/auth.json`，声明 `sandbox { runtime = "host" }` + `model_provider = null`，断言插件成功复用模拟本机凭据完成 Work + `HostEngine` `gatekeeper` + Host 浅克隆只读 `QC`，且 `<HOME>/.codex/config.toml` 未被创建或篡改！
2. **`internal/worker/runner/claude_plugin_integration_test.go`**：
   - 使用 `install-local-plugins.go -only claude -skip-claude-sdk` 构建 Linux 容器包与 `-host` 本机包（配合 `options = { backend = "fake_scripted" }`）；
   - **用例 1（容器沙箱 + 自定义 `model_provider "anthropic"` 全链路）**：绑定 `model_provider`（自定义 `endpoint` + `bearer_token` + `headers`），在真实 Podman 容器（默认 `root` 用户）中跑通 Work → `gatekeeper` → 只读 `QC` 全流程；
   - **用例 2（容器沙箱无凭据阻断门禁）**：容器沙箱下设 `model_provider = null` 且无 `ANTHROPIC_API_KEY`/`ANTHROPIC_AUTH_TOKEN`，断言在进入 `fake_scripted` 会话前即被 `auth.py` 以 `401 AUTHENTICATION` 拦截；
   - **用例 3（`runtime = "host"` 本机 `~/.claude` 凭据复用）**：构造隔离测试 `HOME`/`USERPROFILE` 并写入 `<HOME>/.claude/.credentials.json`，在 `runtime = "host"` + `model_provider = null` 下跑通 Work + `gatekeeper` + 只读 `QC` 全闭环！

---

## 4. 必测验收命令清单

```powershell
# 1. 主仓格式、静态检查与全量 Tier 1 单元测试（含安装器 -host 单测）
gofmt -s -w .
go vet ./...
go test ./... -count=1

# 2. 两个新插件独立测试套件全绿
Push-Location plugins/sofa-harness-codex; go test ./... -count=1; Pop-Location
Push-Location plugins/sofa-harness-claude; uv run pytest -v; Pop-Location

# 3. Tier 2 真实容器与 Host 双模端到端联调（具备 Podman 环境时执行）
go test -tags=integration ./internal/worker/runner -run "Test(Codex|Claude)Plugin" -count=1 -v
```
