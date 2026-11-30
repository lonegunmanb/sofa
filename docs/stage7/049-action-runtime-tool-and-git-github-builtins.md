# 分片 049：`sofa-worker` 侧 `ActionExecutor`、`action "tool"` 隔离执行与内置 `git_push` / `github_pr`

## 1. 目标与边界

1. 新建 `internal/action/runtime`，定义可扩展的 `Handler` 接口与统一执行入口 `Executor`（支持超时控制、`retry` 指数退避重试及敏感环境变量隔离注入）。
2. 实现 `action "tool"` 处理器：复用 `internal/tool/runtime`（`Compiler` + `Executor`）与 `internal/sandbox/runtime`——当绑定 `sandbox.runtime == "host"`（仅 `--dev` 允许）时通过 `HostEngine` 在隔离临时目录运行；当绑定容器运行时时启动无特权一次性短生命周期容器（无 LLM 会话、无嵌套引擎开销，仅注入显式 `env_refs`），执行工具并校验 `postcondition` 与强类型输出。
3. 实现内置宿主动作 `git_push` 与 `github_pr`：直接在可信 `sofa-worker` Go 进程内执行，安全使用 `source` 凭据（`token_ref` / `ssh_key_ref`）推送目标引用，并通过标准 HTTP 客户端调用 GitHub REST API 实现**按分支幂等创建或更新 Pull Request**。

**前置依赖**：`048`。

---

## 2. 涉及包与文件清单

- `internal/action/runtime/{executor.go,tool_handler.go,git_push_handler.go,github_pr_handler.go,github_client.go}`（新增）
- `internal/action/runtime/{executor_test.go,github_pr_handler_test.go,action_integration_test.go}`（新增）
- `internal/worker/daemon/{daemon.go,daemon_test.go}`（暴露 `ExecuteAction` 服务调用入口与 `!DevMode` 对 `host` `sandbox` 的二次拦截）

---

## 3. 实现细则与防坑约束

1. **`action "tool"` 隔离执行与凭据最小化（`tool_handler.go`）**：
   - 仅接收该 `action` 自身 `env_refs` 经 `ConfigActor` 解析出的键值对（绝不注入仓库 `source.token_ref` 或控制面 Token）；
   - 容器模式下按目标容器 `linux/<arch>` 编译缓存 `go_tool` 二进制，只读挂载 `.sofaplan` Bundle（供 `external_tool` 引用模块内脚本）与工具目录，执行单次命令后立即销毁临时容器；若 `ToolResponse.Accepted == false` 或违反 `postcondition`，返回确定性失败诊断。
2. **内置 `git_push` 契约（`git_push_handler.go`）**：
   - `config {}` 参数：`from`（必填代码产出块，如 `caller`）、`into`（必填 `source` 块）、`ref`（必填目标分支或 Tag 名，通过 `ValidateBranchName` 校验）、`force_with_lease`（可选 `bool`，默认 `false`）；
   - 从 `into` 远端检出 `from.commit_sha` 推送至目标 `ref`，输出 `{ url, ref, commit_sha }`。
3. **内置 `github_pr` 幂等 Upsert 契约（`github_pr_handler.go` & `github_client.go`）**：
   - `config {}` 参数：
     - `from`（必填代码产出块，如 `caller`）；
     - `into`（必填 `source` 块，用于解析 GitHub `owner/repo`、API Base URL、`base` 默认分支及认证 Token）；
     - `head_branch`（可选字符串：省略时默认使用 `from.work_branch`；显式指定如 `"feat/${caller.name}"` 时校验合法分支名并禁止与 `base_branch` 相同）；
     - `base_branch`（可选字符串：省略时取 `into.branch`）；
     - `title`（必填非空字符串）；
     - `body`（可选：支持传入字符串或文件型 `artifact` 对象如 `caller.artifact.summary`——传入 `artifact` 对象时由 `sofa-worker` 直接从 `BlobStore` 按 Artifact ID 读取 UTF-8 正文，超长时安全截断并附带提示，无需用户手写文件读取脚本）；
     - `draft`（可选 `bool`，默认 `false`）。
   - **GitHub URL 与认证解析**：
     - 支持 `https://github.com/<owner>/<repo>(.git)`、`git@github.com:<owner>/<repo>(.git)`、`ssh://git@github.com/<owner>/<repo>` 以及自定义域名 GitHub Enterprise（API 地址推导为 `https://<host>/api/v3`，`github.com` 推导为 `https://api.github.com`，测试可通过可选内部 endpoint 覆盖接入本地 `httptest.Server`）；
     - API Token 优先取 `action.env_refs["GITHUB_TOKEN"]`，未声明时自动取 `into` `source` 解析出的 `token_ref`（若仅配了 `ssh_key_ref` 而无 HTTP Token，返回明确报错提示为 `source` 或 `action` 配置 `GITHUB_TOKEN`）。
   - **推送与幂等 PR 逻辑**：
     1. 若显式指定了自定义 `head_branch`（或远端 `head_branch` 尚未指向 `from.commit_sha`），使用 Git 凭据将 `from.commit_sha` 推送更新至远端 `head_branch`（返工后 commit 演进时安全更新同一 PR 分支），并通知控制面将该打开态 PR 分支登记为受保护保留分支（防止 Run 结束时被当作临时中间分支误删）；
     2. 调用 `GET /repos/{owner}/{repo}/pulls?state=open&head={owner}:{head_branch}&base={base_branch}`：
        - **若已存在 OPEN PR**：调用 `PATCH /repos/{owner}/{repo}/pulls/{number}` 幂等更新 `title` 与 `body`，直接复用原 `pr_number`；
        - **若不存在 OPEN PR**：调用 `POST /repos/{owner}/{repo}/pulls` 创建新 PR；
     3. 返回输出 `{ pr_number, pr_url, head_branch, base_branch, head_sha = from.commit_sha }`（以及 `updated_upstream` 留空，因建 PR 尚未合入目标主干）。

---

## 4. 必测 TDD Red → Green 用例清单

- **`internal/action/runtime/github_pr_handler_test.go`（纯内存 `httptest.Server` + 本地裸 Git 仓）**：
  - 首次执行推送 `feat/048` 并创建 PR `#1`；模拟返工产生新 commit 后再次执行同一 `action`，验证远端 `feat/048` 更新至新 SHA 且对 `#1` 发起 `PATCH` 更新而非重复 `POST` 新 PR；
  - `body = caller.artifact.summary` 从内存 `BlobStore` 准确读取 Markdown 内容作为 PR 描述；
  - 覆盖 `github.com` HTTPS/SCP URL 与 GitHub Enterprise URL 解析、缺 Token 报错、5xx 瞬态错误按 `retry` 重试恢复。
- **`internal/action/runtime/executor_test.go` & `action_integration_test.go`**：
  - `action "tool"` 分别在 `host` 模式与容器模式下执行 `go_tool` / `external_tool`，验证 `env_refs` 注入、强类型输出解码及非 `--dev` 守护进程拒绝 `runtime == "host"`。
