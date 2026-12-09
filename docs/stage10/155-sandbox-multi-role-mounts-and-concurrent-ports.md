# 分片 155：沙箱容器多角色挂载（`expert1`/`expert2`）与非 Linux 并发插件端口映射

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [qc-duo-review-arbitration-design.md](./qc-duo-review-arbitration-design.md) §4。
> **前置依赖**：分片 `152`（`internal/arbitrator/spec` 已合并）。

---

## 1. 本分片唯一目标与禁区（给开发 Agent 的硬边界）

- **唯一目标**：
  1. 在 `internal/sandbox/runtime/spec.go` 新增角色常量 **`NodeExpert1Role = "expert1"`**、**`NodeExpert2Role = "expert2"`** 与并发端口常量 **`ContainerExpert1PluginPort = 19501`**、**`ContainerExpert2PluginPort = 19502`**；
  2. 扩展 `NodeContainerSpec` 增加可选的 `Expert1*` / `Expert2*` 5 类目录字段（`HarnessDir`、`SkillsDir`、`ToolsDir`、`SessionStoreDir`、`ToolIPCDir`）以及 `ExtraPluginPorts []int`；仅当对应目录非空时才追加至 `RoleMounts`，零配置 `arbitrator` 时生成的容器参数与现行**逐字节完全一致**；
  3. 在 `internal/sandbox/runtime/podman.go`（覆盖 `podman` / `docker` / `nerdctl` / `katacontainer` / `gvisor` 统一容器启动逻辑）：
     - `PublishPluginPort == true` 且 `len(ExtraPluginPorts) > 0` 时，额外追加 `-p 127.0.0.1::<port>` 映射；
     - 启动后通过既有的 `inspectPublishedPort` 查询每个额外端口映射出的宿主机随机端口，填充到 `NodeContainerHandle.ExtraHostPluginPorts map[int]int`；
  4. 在 `internal/worker/runner/node_container.go` 扩展 `nodeContainerStartParams` 与 `NodeContainerTarget`：
     - 支持传入可选 `Expert1Harness`、`Expert2Harness` 及对应隔离目录；
     - `startNodeContainerForEpoch` 自动调用 `prepareNodeHarnessDir` 准备两个专家的 Harness 插件目录（**保证带 `arbitrator` 的沙箱启动时同步挂载对应 Harness 插件**），并在非 Linux 宿主机自动附带 `ExtraPluginPorts: [19501, 19502]`；
     - `NodeContainerTarget` 记录 `ExtraHostPluginPorts map[int]int` 供后续分片 `156` 并发拨号。
- **严禁触碰的禁区**：
  - **严禁**在本分片修改 `WorkerRunner.Run` 的 QC 主循环逻辑（留在分片 `156`）；
  - **严禁**修改 `internal/actor/*`、`internal/session/*`、`web/*`；
  - **严禁**更改无 `arbitrator` 时单端口 `19500` 及 `work`/`qc` 角色挂载的任何现有行为。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Modify | `internal/sandbox/runtime/spec.go` | 新增 `NodeExpert1Role`、`NodeExpert2Role`、`NodeExpert1ToolIPCDir`、`NodeExpert2ToolIPCDir`、`ContainerExpert1PluginPort = 19501`、`ContainerExpert2PluginPort = 19502`；扩展 `NodeContainerSpec`（`Expert1*` / `Expert2*` 目录与 `ExtraPluginPorts []int`）、`NodeContainerHandle`（`ExtraHostPluginPorts map[int]int`）与 `BuildNodeContainerMounts` |
| Modify | `internal/sandbox/runtime/podman.go` | 在 `buildRunArgs` / `StartNodeContainer` 中为 `ExtraPluginPorts` 追加 `-p 127.0.0.1::<p>` 并回填 `ExtraHostPluginPorts` |
| Modify | `internal/sandbox/runtime/podman_test.go` | 单元测试：无 `ExtraPluginPorts`/无 `Expert*` 时与现行参数逐字节一致；开启 `Expert1`/`Expert2` 时验证 10 条新增 `RoleMounts` 与 `-p 127.0.0.1::19501`、`-p 127.0.0.1::19502` 参数及 `ExtraHostPluginPorts` 解析 |
| Modify | `internal/worker/runner/node_container.go` | `nodeContainerStartParams` 新增 `Expert1Harness`/`Expert2Harness` 及 2 组角色目录字段；`NodeContainerTarget` 新增 `ExtraHostPluginPorts map[int]int`；`startNodeContainerForEpoch` 准备专家 Harness 目录并在 `HostOS != "linux"` 且存在专家 Harness 时填入 `ExtraPluginPorts: []int{19501, 19502}` |
| Modify | `internal/worker/runner/node_container_test.go` | Tier 1 单测：验证 `Expert1Harness`/`Expert2Harness` 为 `nil` 时零额外调用；非 `nil` 时精准准备 2 个专家 Harness 目录、传递 `RoleMounts` 与非 Linux 下的 `ExtraPluginPorts` |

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
gofmt -w internal/sandbox/runtime internal/worker/runner
go vet ./...
go test ./internal/sandbox/runtime/... ./internal/worker/runner/... -count=1
go test ./... -count=1
```
全绿后原子 `git commit` & `git push`。
