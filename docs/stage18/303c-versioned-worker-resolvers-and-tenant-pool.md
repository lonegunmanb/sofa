# 分片 303c：`nib/worker` 租户隔离版本化 Resolver、无锁准入与策略标志

> **上位规范**：执行本分片前必须通读 [nib-extraction-readiness-and-versioned-plugins-design.md](./nib-extraction-readiness-and-versioned-plugins-design.md)（§1、§3.2）。
> **所属阶段**：Stage 18 Track B（共享集群版本化插件体系第 3 片：Worker 执行面与安全进程池）
> **前置依赖**：`299b`、`303b`。
> **工作量预算**：`C=3 (租户隔离 VersionedExecutorResolver 与 LRU/E-Stop 清理 / 分级白名单 VersionedHostHelperResolver / handlers.go 锁内 CanAdmit + 锁外 Acquire 与 CLI 策略标志), B=3 (nib/worker handlers+worker+execute 边界 + nib/plugin/installer 边界 + nib/cmd/nib CLI 边界), L=1 (增量接入), S=4 (锁外下载失败回滚预留 / 跨租户进程隔离 / Executor 与 HostHelper 分级白名单 / MaxPooledExecutors 上限与关闭回收), G=0 => SWU=11`（上限 `<=12`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：在 `nib/worker` 中实现安全、租户隔离、无锁阻塞的动态版本化插件解析与进程池管理，并在 `nib/cmd/nib/worker_cmd.go` 暴露运维信任策略标志：
  1. **租户隔离 `VersionedExecutorResolver`（新建 `nib/worker/versioned_resolvers.go`）**：
     - **`CanAdmit(ref *model.PluginRef) error`**：纯内存 O(1) 检查（零 I/O）——校验 `executorPolicy.Validate(ref)` 且 `ref.AssetForPlatform(runtime.GOOS, runtime.GOARCH)` 存在；
     - **`Acquire(ctx, namespace, ref) (executor.Executor, func(), error)`**：通过 `CacheStore.Ensure` 完成白名单 + 平台 SHA-256 校验（含缓存命中复验）后，按 **`(Namespace, Source, Version, SHA256)`** 键入进程池拉起/复用外部 `process.Executor`（绝不跨租户共享同一 OS 进程），维护活跃引用计数、强制 `MaxPooledExecutors` 上限（空闲 LRU 淘汰）与 `IdleTTL` 回收；
     - 提供 `CloseAll()` / `EmergencyTerminate()` 接入 `TaskWorker.closeExecutors()` 与 `EmergencyStop`。
  2. **独立分级白名单 `VersionedHostHelperResolver`（同文件）**：
     - 实现 `299a` 的 `HostHelperResolver.Resolve(ctx, task, name)`；
     - 按 `(helper_name, source)` 校验独立的 `hostHelperPolicy`（`Executor` 白名单绝不隐式授予 `HostHelper` 权限）；
     - 校验通过后经 `CacheStore.Ensure` 获取已验摘要二进制，并采用不可覆盖的固定约定 `<binary> host-helper <name>` 构造 `ExternalHostHelper`（严禁从任务接收任意 `Args`）。
  3. **打通 `nib/worker` 注册上报、无锁准入与退出引用计数归还（`nib/worker/worker.go`、`handlers.go`、`execute.go`、`types.go`）**：
     - `registerRequestLocked()` 将运维配置的 `AllowedExecutorSources` 上报给 `ProcessRegistryActor`；
     - `beginStartReserve`（`w.mu` 锁内）在 `req.Spec.ExecutorRef != nil` 时调用纯内存 `CanAdmit`（零 I/O）决定 `ExecutorSupported`；
     - 在 **`w.mu` 锁外**（与 `resolveSecrets` / `startLLMProxy` 并列）执行 `Acquire`，若下载或握手失败则在 `rollbackStartReserve` 中洁净回滚预留并调用 `release`；任务启动后在 `nib/worker/execute.go` 的 `runTask` 退出清理链中 `defer act.releaseExec()` 归还进程池活跃引用计数，绝不长时间占用 `w.mu` 或泄漏引用计数。
  4. **暴露 `nib worker` 策略标志（`nib/cmd/nib/worker_cmd.go`）**：
     - 新增 `--plugin-cache-dir`、`--plugin-offline`、`--allow-executor-source`（可重复）、`--allow-host-helper-source <helper>=<source>`（可重复，按 helper 名绑定源）、`--plugin-idle-ttl`（默认 `10m`）、`--plugin-max-pooled`（默认 `16`）；
     - 默认白名单为空（Fail-Closed）。
- **严禁触碰的禁区**：
  - 严禁在 `w.mu` 锁内执行任何磁盘或网络 I/O；
  - 严禁跨 `Namespace` 复用同一个外部 Executor OS 进程；
  - 严禁修改 `nib/actor/registry` 或 TLA+ 规约。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Create | `nib/worker/versioned_resolvers.go` | 租户隔离 `VersionedExecutorResolver`（LRU/IdleTTL/CloseAll）与 `(helper,source)` 分级 `VersionedHostHelperResolver` |
| Create | `nib/worker/versioned_resolvers_test.go` | 覆盖跨租户进程隔离、分级白名单拒止、上限淘汰、锁外失败回滚与 E-Stop 清理单测 |
| Modify | `nib/worker/types.go` | `Options` 新增可选 `VersionedExecutors` / `AllowedExecutorSources` 配置 |
| Modify | `nib/worker/worker.go` | `registerRequestLocked` 上报 `AllowedExecutorSources`；`closeExecutors` 与 E-Stop 接入 `CloseAll` |
| Modify | `nib/worker/handlers.go` | `beginStartReserve` 锁内 `CanAdmit` + 锁外 `Acquire` 与 `rollbackStartReserve` 预留回滚 |
| Modify | `nib/worker/execute.go` | `runTask` 退出清理链 `defer act.releaseExec()` 归还进程池活跃引用计数 |
| Modify | `nib/cmd/nib/worker_cmd.go` | 接线 `--plugin-cache-dir`、`--plugin-offline`、`--allow-executor-source`、`--allow-host-helper-source` 等标志 |

---

## 3. 实施要点与验收门禁

1. **防回归与安全红线**：必须有单测验证：(a) 两租户同版本任务获得不同 PID 的 Executor 进程；(b) 锁外 `Acquire` 失败后 `activeTask` 预留被彻底回滚、无租约泄漏；(c) 仅放行 `--allow-executor-source` 未放行 `--allow-host-helper-source` 时调用 `PrepareHostHelper` 必被拒绝。
2. **验收命令**：
   - `go test -race ./nib/worker/... ./nib/cmd/nib/...`
   - `go run ./cmd/nibboundary ./nib/...`
   - `go run ./scripts/check-go-quality.go`
