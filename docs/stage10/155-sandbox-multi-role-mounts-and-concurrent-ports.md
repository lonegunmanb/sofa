# 分片 155：沙箱容器多角色挂载（`expert1`/`expert2`）与非 Linux 并发插件端口映射

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [qc-duo-review-arbitration-design.md](./qc-duo-review-arbitration-design.md) §4。
> **前置依赖**：分片 `152`（`internal/arbitrator/spec` 已合并）。

---

## 1. 本分片唯一目标与禁区（给开发 Agent 的硬边界）

- **唯一目标**：
  1. 在 `internal/sandbox/runtime/spec.go` 新增角色常量 **`NodeExpert1Role = "expert1"`**、**`NodeExpert2Role = "expert2"`** 与并发端口常量 **`ContainerExpert1PluginPort = 19501`**、**`ContainerExpert2PluginPort = 19502`**；
  2. 扩展 `NodeContainerSpec` 增加可选的 `Expert1*` / `Expert2*` 5 类目录字段（`HarnessDir`、`SkillsDir`、`ToolsDir`、`SessionStoreDir`、`ToolIPCDir`）以及 `ExtraPluginPorts []int`；仅当对应目录非空时才追加至 `RoleMounts`，零配置 `arbitrator` 时生成的容器参数与现行**逐字节完全一致**；
  3. 在 `internal/sandbox/runtime/podman.go` 与 **`internal/sandbox/runtime/sidecar.go`**（覆盖常规容器与 `container_nesting` 嵌套容器两条路径）：
     - `PublishPluginPort == true` 且 `len(ExtraPluginPorts) > 0` 时，在常规容器 `podman.go`（或开启 `container_nesting` 时在负责网络命名空间的 `sidecar.go`）额外追加 `-p 127.0.0.1::<port>` 映射；
     - 启动后通过既有方法 **`e.Port(ctx, name, port)` + `parseHostPort`** 查询每个额外端口映射出的宿主机随机端口，填充到 `NodeContainerHandle.ExtraHostPluginPorts map[int]int`；
  4. **打通非 Linux 容器内并发端口全链路（防 `EADDRINUSE`）**：
     - 扩展 `internal/harness/runtime/exec_runner.go` 的 `ExecRunnerSpec` 增加 `ContainerPluginPort int`（零值默认回退 `19500`），使 `buildContainerHandshakeEnv` 按该端口注入 `PLUGIN_MIN_PORT`/`PLUGIN_MAX_PORT`，并同步更新 `PluginToHost` / `HostToPlugin` 按 `ContainerPluginPort` 执行双向地址重写；
     - 扩展 `internal/worker/runner/types.go` 的 `NodeContainerTarget.Role(phase)` 正确识别 `"expert1"` 与 `"expert2"`（不再全部落入 `"work"`），并使 `ContainerSessionLauncher.Launch` 按角色路由至 `/.sofa/harness/{expert1,expert2}` 及对应 `ContainerPluginPort`/`HostPluginPort`；
  5. 在 `internal/worker/runner/node_container.go` 扩展 `nodeContainerStartParams` 与 `NodeContainerTarget`，准备专家 Harness 目录并在非 Linux 宿主机自动附带 `ExtraPluginPorts: [19501, 19502]`；
  6. 在 `internal/sandbox/runtime/spec.go`（及 `podman.go`/`host.go`）为 Gatekeeper 执行补充通过态输出摘要采集：**严禁修改 `Engine.RunGatekeepers` 接口方法签名**（避免破坏全仓 12 处实现与调用点），改为在入参结构体 `GatekeeperRunSpec` 新增可选输出切片指针 **`Results *[]GatekeeperRunResult`**（`GatekeeperRunResult{Name, ExitCode, OutputTail}`，当 `spec.Results != nil` 时由 `PodmanEngine` 与 `HostEngine` 在每个 Gatekeeper 通过后追加尾部 `<= 8 KiB` 输出摘要，`DispatchEngine` 零改动自动透传）。
- **严禁触碰的禁区**：
  - **严禁**在本分片修改 `WorkerRunner.Run` 的 QC 主循环逻辑（留在分片 `156`）；
  - **严禁**修改 `internal/actor/*`、`internal/session/*`、`web/*`；
  - **严禁**更改无 `arbitrator` 时单端口 `19500` 及 `work`/`qc` 角色挂载的任何现有行为。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Modify | `internal/sandbox/runtime/spec.go` | 新增 `NodeExpert1Role`、`NodeExpert2Role`、`NodeExpert1ToolIPCDir`、`NodeExpert2ToolIPCDir`、`ContainerExpert1PluginPort = 19501`、`ContainerExpert2PluginPort = 19502`、`GatekeeperRunResult`；**保持 `Engine.RunGatekeepers` 签名不变**，在 `GatekeeperRunSpec` 新增 `Results *[]GatekeeperRunResult`；扩展 `NodeContainerSpec`（`Expert1*`/`Expert2*` 目录与 `ExtraPluginPorts []int`）、`NodeContainerHandle`（`ExtraHostPluginPorts map[int]int`）与 `BuildNodeContainerMounts` |
| Modify | `internal/sandbox/runtime/podman.go`、`sidecar.go`、`host.go` | `podman.go` 与 `sidecar.go` 为 `ExtraPluginPorts` 追加 `-p 127.0.0.1::<p>` 并经 `e.Port` + `parseHostPort` 回填 `ExtraHostPluginPorts`；`podman.go` 与 `host.go` 在 Gatekeeper 通过时同步采集每项尾部 `<= 8 KiB` 输出摘要 |
| Modify | `internal/harness/runtime/exec_runner.go`、`exec_runner_test.go` | `ExecRunnerSpec` 新增 `ContainerPluginPort int`（默认 `19500`）；`buildContainerHandshakeEnv` 注入对应 `PLUGIN_MIN_PORT`/`PLUGIN_MAX_PORT`；`PluginToHost` / `HostToPlugin` 按 `ContainerPluginPort` 转换 |
| Modify | `internal/worker/runner/types.go`、`node_container.go` | `NodeContainerTarget` 新增 `ExtraHostPluginPorts`、`PluginPortForRole`；`NodeContainerTarget.Role(phase)` 识别 `"expert1"`/`"expert2"`；`ContainerSessionLauncher.Launch` 透传角色与 `ContainerPluginPort`/`HostPluginPort`；`startNodeContainerForEpoch` 准备专家 Harness 并下发 `ExtraPluginPorts` |
| Modify | `internal/sandbox/runtime/podman_test.go`、`internal/worker/runner/node_container_test.go` | Tier 1 单测：无 `arbitrator` 参数零变化；开启 `Expert1`/`Expert2` 时验证 10 条新增 `RoleMounts`、常规与 `sidecar` 端口映射、`exec_runner` `19501`/`19502` 握手与双向端口重写、`Role("expert1")` 路由与 Gatekeeper 通过态输出采集 |

---

## 3. 核心契约与保姆级 TDD 执行步骤

### 3.1 `RoleMounts` 路径映射规范

当 `Expert1HarnessDir != ""` 时，按与 `work`/`qc` 完全对称的规则追加挂载（`Expert2*` 同构）：

| 宿主机目录字段 | 容器挂载目标 | 模式 |
| :--- | :--- | :---: |
| `Expert1HarnessDir` | `/.sofa/harness/expert1` | `:ro` |
| `Expert1SkillsDir` | `/.sofa/skills/expert1` | `:ro` |
| `Expert1ToolsDir` | `/.sofa/tools/expert1` | `:ro` |
| `Expert1SessionStoreDir` | `/.sofa/session-store/expert1` | `:rw` |
| `Expert1ToolIPCDir` | `/.sofa/tool-ipc/expert1` | `:rw` |

> **权限红线（沿用 Stage 9 Track C 分片 133 契约）**：`Expert1ToolIPCDir` 与 `Expert2ToolIPCDir` 在容器模式下必须在宿主机创建后显式 `os.Chmod(dir, 0o711)`，确保非 root 容器用户与 Rootless Podman 可穿越但不可枚举。

### 3.2 `SessionLaunchTarget` 端口选择 helper

在 `internal/worker/runner/node_container.go` 提供纯函数：
```go
func (t *NodeContainerTarget) PluginPortForRole(role string) (containerPort int, hostPort int, ok bool)
```
- `role == sandboxruntime.NodeWorkRole || role == sandboxruntime.NodeQCRole` → `(19500, t.HostPluginPort, t.HostPluginPort > 0)`
- `role == sandboxruntime.NodeExpert1Role` → `(19501, t.ExtraHostPluginPorts[19501], t.ExtraHostPluginPorts[19501] > 0)`
- `role == sandboxruntime.NodeExpert2Role` → `(19502, t.ExtraHostPluginPorts[19502], t.ExtraHostPluginPorts[19502] > 0)`

### 3.3 Step 1（Red）→ Step 2（Green）→ Step 3（Verify & Commit）

先在 `podman_test.go` 与 `node_container_test.go` 编写失败测试，确认红灯后实现，最后验证全仓：
```powershell
gofmt -w internal/sandbox/runtime internal/harness/runtime internal/worker/runner
go vet ./...
go test ./internal/sandbox/runtime/... ./internal/harness/runtime/... ./internal/worker/runner/... -count=1
go test ./... -count=1
```
全绿后原子 `git commit` & `git push`。
