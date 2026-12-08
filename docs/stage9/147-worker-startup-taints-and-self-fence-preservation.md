# 分片 147：`sofa worker --taint` 启动初始污点与 `WorkerDaemon` `selfFenceAndRotate` 动态污点无损保持

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [worker-taints-tolerations-and-lifecycle-events-design.md](./worker-taints-tolerations-and-lifecycle-events-design.md) §2.4。
> **前置依赖**：`145`（`RegisterProcessReq.Taints` 与 `HeartbeatResp.{Taints,TaintsKnown}`）。

---

## 1. 本分片唯一目标与禁区（给开发 Agent 的硬边界）

- **唯一目标**：精准落实用户冻结的 Worker 进程重启 vs 存活期自愈污点生命周期铁律：
  1. **启动期 `--taint` 标志与 `SOFA_WORKER_TAINTS` 环境变量**：
     - `sofa worker` 与 `sofa server --dev`（内嵌开发 Worker）均新增 `--taint`（`StringSlice` / 可重复 `--taint a --taint b` 或逗号分隔 `--taint a,b`）以及环境变量回退 `SOFA_WORKER_TAINTS`（显式命令行标志优先于环境变量）；
     - 启动期在连接 Dapr / 初始化 BlobStore 之前，使用 `corespec.NormalizeTaintSet` 完成格式与 `<= 64` 上限校验，非法值直接作为用法错误（退出码 `2`）快速失败；
  2. **真进程重启清零污点**：
     - 每次 `sofa worker` 进程全新启动时生成全新 UUID `process_id`，若未传 `--taint` 且未设 `SOFA_WORKER_TAINTS`，`InitialTaints` 为 `nil`——**重启后天然无污点**；若带 `--taint` 启动，则首次 `RegisterProcess` 即原子携带该污点集（且因初始 `ActiveSlots == 0`，控制面自动发出 `reason = "tainted_while_idle"` 的 `drained` 事件）；
  3. **进程未退出仅触发 `selfFenceAndRotate` 时保留动态污点**：
     - `WorkerDaemon` 新增受 `d.mu` 保护的 `currentTaints []string`（初值为 `slices.Clone(opts.InitialTaints)`）；
     - 在 `heartbeatLoop` 中：每当 `Heartbeat` 返回 `resp != nil && resp.TaintsKnown`（**包含**正常 `StatusHealthy` 心跳与因断网超时被判 `DEAD` 返回 `FenceRequired: true` 的那一次心跳！），**先**用 `slices.Clone(resp.Taints)` 更新 `d.currentTaints`，**再**在 `FenceRequired || Status == StatusDead` 时调用 `d.selfFenceAndRotate(ctx, pid)`；
     - `selfFenceAndRotate` 构造新 `newPID` 的 `RegisterProcessReq` 时，将 `Taints: inheritedTaints`（即刚才同步到的 `d.currentTaints`）一并传入控制面！从而保证：**只要 OS 进程没有真正重启，即便中途网络闪断触发 `selfFenceAndRotate` 旋转了 `process_id`，此前通过 API / MCP / CLI 动态打上的污点（或动态清空后的无污点状态）也会 100% 无损延续到新 `process_id` 上！**
- **严禁触碰的禁区**：
  - **严禁**在本分片将动态污点写入宿主机磁盘文件（写盘会导致进程真正重启后意外残留旧动态污点，违背“重启不声明污点就是没污点”的核心契约！）；
  - **严禁**修改 `internal/server/*`、`internal/mcpserver/*` 或 `web/*`。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Modify | `internal/worker/daemon/daemon.go` | `Options.InitialTaints`、`d.currentTaints`、首次 `Start()` `RegisterProcessReq.Taints`、`heartbeatLoop` 同步 `resp.TaintsKnown`、`selfFenceAndRotate` 继承 `currentTaints` |
| Modify | `internal/worker/daemon/daemon_test.go` | 初始污点注册、心跳同步动态增/删污点、`selfFenceAndRotate` 继承动态污点 vs 新建 `WorkerDaemon` 实例模拟真重启清零污点单测 |
| Modify | `internal/cli/worker_cmd.go`、`worker_cmd_test.go` | `--taint` 标志、`EnvWorkerTaints = "SOFA_WORKER_TAINTS"`、`ResolveWorkerTaints` 优先级与用法错误校验、注入 `daemon.Options.InitialTaints` |
| Modify | `internal/cli/server_cmd.go`、`server_cmd_test.go` | `--dev` 模式下支持 `--taint` / `SOFA_WORKER_TAINTS` 透传内嵌 `WorkerDaemon`；**非 `--dev` 模式下显式传 `--taint` 固定返回 `*usageError`（退出码 `2`）拒绝启动** |

---

## 3. 保姆级 TDD 执行步骤

### Step 1（Red）：编写失败单测

1. **`internal/cli/worker_cmd_test.go`**：
   - `ResolveWorkerTaints`：
     - 未传标志且无环境变量 → `nil, nil`；
     - `SOFA_WORKER_TAINTS="b,a,b"` → `["a", "b"], nil`；
     - 命令行 `--taint c --taint d,c` 覆盖环境变量 `SOFA_WORKER_TAINTS="a"` → `["c", "d"], nil`；
     - **Fail-Closed 空段拦截**：显式传 `--taint ""`（如脚本误传未定义变量 `"$UNSET"`）、`--taint "a,,b"`、`--taint "a,"` 或非法污点 `--taint "bad taint"` → 一律返回 `*usageError`（退出码 `2`）；非 `--dev` 模式下执行 `sofa server --taint a` → 返回 `*usageError`（退出码 `2`）。
2. **`internal/worker/daemon/daemon_test.go`**：
   - **真进程重启对照**：实例 1 无 `InitialTaints` 启动 → 控制面通过 `UpdateTaints` 动态打上 `["upgrading"]` → `Stop()` 实例 1 并新建实例 2（不传 `InitialTaints`，模拟进程重启）→ 断言实例 2 注册在 `ProcessRegistryActor` 上的 `Taints` 为空 `[]`！
   - **进程未退出 `selfFenceAndRotate` 继承（含断网期间刚被打污点与首次重注册瞬态失败两大极限竞态）**：
     - 实例 1 无 `InitialTaints` 启动 → 断网超时在 `ProcessRegistryActor` 被标为 `DEAD`（或断网前动态打上 `["upgrading"]`，甚至在 `SUSPECT` 期间被打上 `["upgrading"]` 后转 `DEAD`）→ 网络恢复后下一次 `Heartbeat` 收到 `{Status: DEAD, FenceRequired: true, TaintsKnown: true, Taints: ["upgrading"]}` → 触发 `selfFenceAndRotate` 注册 `newPID` → 断言 `ProcessRegistryActor` 中 `newPID` 的 `Taints` 精确等于 `["upgrading"]`！
     - **首次重注册瞬态超时保护回归**：令 `selfFenceAndRotate` 中 `newPID` 的首次 `RegisterProcess` 网络超时失败 → 下一次 `Heartbeat(newPID)` 命中注册表未知记录返回 `{Status: DEAD, FenceRequired: true, TaintsKnown: false, Taints: nil}` → 断言因 `TaintsKnown == false`，`d.currentTaints` **绝不被覆盖清空**，第二次 `selfFenceAndRotate` 重试注册成功后新记录依然完整保留 `["upgrading"]`！
     - 反向验证：实例 1 带 `InitialTaints: ["boot-taint"]` 启动 → 运行期运维通过 `UpdateTaints` 清空污点为 `[]` → 心跳同步 `currentTaints = []` → 触发 `selfFenceAndRotate` → 断言 `newPID` 的 `Taints` 保持清空后的 `[]`（不会幽灵复活已取消的 `boot-taint`）！

运行红灯验证：
```powershell
go test ./internal/worker/daemon/... ./internal/cli/... -count=1
```

---

### Step 2（Green）：实现 `ResolveWorkerTaints` 与 `WorkerDaemon` 污点同步

1. **`ResolveWorkerTaints(flagValues []string, flagChanged bool, lookup func(string) (string, bool)) ([]string, error)`**：
   - 若 `flagChanged`：**严格 Fail-Closed**——若 `len(flagValues) == 0` 返回用法错误；逐项按 `strings.Split(raw, ",")` 切分，**任何子段 `strings.TrimSpace(part) == ""`（如 `--taint ""`、`--taint "gpu,,canary"`、`--taint "gpu,"`）直接返回用法错误**（绝不静默吞掉空段导致机器无污点裸奔！），全部子段送入 `corespec.NormalizeTaintSet`；
   - 若 `!flagChanged && lookup != nil`：读取 `SOFA_WORKER_TAINTS`；若未设置或 `strings.TrimSpace(raw) == ""` 返回 `nil, nil`，若非空则同样按 `strings.Split(raw, ",")` 严检无空段后调用 `corespec.NormalizeTaintSet`。
2. **`WorkerDaemon`（`internal/worker/daemon/daemon.go`）**：
   - `Start` 首次调用 `RegisterProcess` 时传 `Taints: slices.Clone(d.currentTaints)`；
   - `heartbeatLoop` 中：
     ```go
     if resp != nil && resp.TaintsKnown {
         d.mu.Lock()
         d.currentTaints = slices.Clone(resp.Taints)
         d.mu.Unlock()
     }
     if resp != nil && (resp.FenceRequired || resp.Status == registry.StatusDead) {
         d.selfFenceAndRotate(ctx, pid)
     }
     ```
   - `selfFenceAndRotate` 在持 `d.mu` 读取 `newAppID` 时同步拷贝 `inheritedTaints := slices.Clone(d.currentTaints)`，填入第 `809` 行的 `RegisterProcessReq{..., Taints: inheritedTaints}`。

---

### Step 3（Verify）：全套验收命令

```powershell
gofmt -s -w internal/worker/daemon internal/cli
go vet ./...
go test ./... -count=1
```
