# 分片 170：Worker 活跃会话登记表与独立只读旁路执行器（`internal/worker/runner`）

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [sidecar-ask-native-fork-design.md](./sidecar-ask-native-fork-design.md)（尤其 D2、D4、D6、D7）。
> **前置依赖**：`168`。

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. 在 `internal/worker/runner` 新增线程安全的活跃会话元数据登记表 **`LiveSessionRegistry`**（归属于每次 `WorkerRunner.Execute`）：
     - 每当 `work` 或 `qc` 阶段 `OpenSession` 成功，登记该角色的 `LiveSessionRecord`（包含 `Role`、`SessionID`、`SupportsSessionFork`、`HarnessName`、`HarnessDir`、`Model`、`Profile`、`ReasoningEffort`、`Provider`、`HarnessEnv`、`HarnessOptionsJSON`、`WorkingDirectory`、`SessionStoreDir`、`Sandbox`、`ExecRoot`、`ArtifactsDir`、`ImportsDir`、`BundleDir`、`HostWorkspaceDir`）；
     - 同步跟踪当前活跃角色 `ActiveRole`；
     - 暴露只读查询方法 `Snapshot()` 与 `Resolve(role string) (LiveSessionRecord, error)`（`role == ""` 取当前活跃角色；指定 `work`/`qc` 时按角色查找，找不到返回 `ErrSidecarSessionNotFound`）。
  2. 新增 **`SidecarExecutor`** 与 **`SidecarSession`** 抽象：
     - **容器模式**：调用 `sandboxruntime` 启动一个**独立的轻量只读旁路容器**（严禁修改 `NodeContainerSpec`）：
       - `/workspace` 以 `:ro` 只读挂载 `HostWorkspaceDir`；
       - `/.sofa/artifacts`、`/.sofa/imports`、`/.sofa/bundle`、`/.sofa/harness` 全部 `:ro` 只读挂载；
       - `/.sofa/session-store` 挂载源角色的 `SessionStoreDir`（`:rw`）；
       - 使用独立插件通道（Linux 独立 UDS；非 Linux 独立随机回环端口 `-p 127.0.0.1::19500`）；
     - **Host 模式（`sandbox.runtime == "host"`）**：在宿主机拉起旁路插件进程，`PreToolUseHook` 使用 `session.IsReadOnlyBuiltInTool` 白名单硬拦截写工具与 shell；
     - 两种模式下均固定：`PermissionMode = "read_only"`、`ForkFromSessionID = rec.SessionID`、`HostTools = nil`（零 `sofa_*` / `go_tool` / `external_tool`）、`MCPServers = nil`、完全复用源会话 `(Model, Profile, ReasoningEffort, Provider, HarnessEnv, HarnessOptionsJSON)`；
     - 注入简洁的旁路只读系统提示词（声明当前为只读旁路提问会话，严禁尝试修改文件或调用工作流状态工具，直接基于历史上下文与只读工作区回答问题）；
     - `Close(ctx)` 负责 `CloseSession` + 关闭插件客户端 + 强制移除独立旁路容器（幂等、防泄漏）。
  3. 在 `WorkerRunner.Execute` 中接入 `LiveSessionRegistry`（通过 `ExecuteRequest.LiveSessions *LiveSessionRegistry` 或回调暴露给上层 `WorkerDaemon`），并在 `LogEvent` / `EventSessionOpened` 中记录 `SupportsSessionFork`。
- **严禁触碰的禁区**：
  - 严禁修改 `NodeContainerSpec` 既有字段与主节点共享容器启动参数；
  - 严禁触碰 `internal/worker/daemon/**`（留给 `171`）、`internal/actor/**`、`internal/server/**`、`web/**`；
  - 严禁向 `wontonsched` 申请或释放槽位。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Modify | `internal/session/gates.go` | 导出 `IsReadOnlyBuiltInTool(toolName string) bool`（封装既有 `isReadOnlyBuiltInTool`）供 `SidecarExecutor` Host 模式复用 |
| Create | `internal/worker/runner/sidecar_registry.go` | `LiveSessionRecord`、`LiveSessionRegistry`、`ErrSidecarSessionNotFound`、`ErrSidecarUnsupported` |
| Create | `internal/worker/runner/sidecar_executor.go` | `SidecarSession`、`SidecarExecutor`、独立 `:ro` 容器构建、Host 模式 `PreToolUse` 白名单、只读系统提示词与幂等清理 |
| Modify | `internal/worker/runner/worker_runner.go` & `types.go` | `ExecuteRequest` 增加可选 `OnLiveSessionRegistry` / `LiveSessions` 注入；Work/QC `OpenSession` 成功后登记到 `LiveSessionRegistry` 并更新 `ActiveRole` |
| Create | `internal/worker/runner/sidecar_executor_test.go` | 单元与假插件测试：验证 `:ro` 挂载规格、零 `host_tools`、空 `mcp_servers`、`ForkFromSessionID` 透传、Host 白名单拦截、不支持 fork 报错与幂等 `Close` |

---

## 3. 核心契约与验收标准

1. **挂载只读红线单测**：必须显式断言容器模式下 `/workspace` 挂载 `ReadOnly == true`，`/.sofa/artifacts` / `/.sofa/imports` / `/.sofa/harness` 均为 `ReadOnly == true`，且 `OpenSessionRequest.HostTools` 为空、`MCPServers` 为空、`PermissionMode == "read_only"`、`ForkFromSessionID == source.SessionID`。
2. **不支持快速失败**：当源会话 `SupportsSessionFork == false` 时，`SidecarExecutor.Open` 在**启动旁路容器之前**直接返回 `ErrSidecarUnsupported`（零容器启动开销）。
3. **测试验证**：`gofmt` + `go vet ./...` + `go test ./internal/session/... ./internal/worker/runner/... -count=1` + 全仓 `go test ./... -count=1` 全绿。
