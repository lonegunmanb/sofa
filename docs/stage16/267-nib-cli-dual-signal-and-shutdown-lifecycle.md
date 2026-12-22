# 分片 267：`nib/daprhost` 子进程组隔离与 `cmd/nib` 双信号（`SIGINT`/`SIGTERM`）接入

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [worker-graceful-shutdown-and-evacuation-design.md](./worker-graceful-shutdown-and-evacuation-design.md)（尤其是 §1.2、§3.4）。
> **所属阶段**：Phase 1（核心协议与形式化验证）
> **前置依赖**：`266`。
> **工作量预算**：`C=2, B=2, L=2 (nib/daprhost + cmd/nib 外科手术式改造), S=3, G=0 => SWU=9`（上限 `<=10`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. **隔离 `nib/daprhost` 托管子进程组**：在 `nib/daprhost/process_unix.go` 与 `nib/daprhost/process_windows.go` 为 `startManagedProcess`（`nib/daprhost/manager.go:863-882`）配置平台进程组属性（Unix `Setpgid: true`、Windows `CreationFlags: syscall.CREATE_NEW_PROCESS_GROUP`），确保交互式首次 `Ctrl+C`（`SIGINT`/`CTRL_C_EVENT`）**不会直接杀死托管的 `daprd` / `scheduler`**，同时确认 `stopChildProcess` 在 `mgr.Stop()` 时仍能干净回收子进程。
  2. **实现 `cmd/nib` 双信号与两级上下文**：监听 `os.Interrupt` 与 `syscall.SIGTERM`（注：Windows 下 `signal.Notify` 接受 `syscall.SIGTERM`，但控制台实际投递 `os.Interrupt`），提供 `gracefulCtx`（首次信号取消）与 `forceCtx`（二次信号取消），支持测试注入信号通道。
  3. **接入 `cmd/nib/worker_cmd.go` 与 `cmd/nib/server_cmd.go`**：
     - `newTaskWorker` 注入 `ShutdownPublisher: worker.DaprShutdownPublisher{ClientProvider: provider}`；
     - 首次信号触发 `w.BeginGracefulShutdown(runCtx)` 时，**保持 `w.Start` 心跳循环、回调 HTTP `svc` 与托管 `mgr` 存活**（无默认超时，无限等待）；
     - 待 `BeginGracefulShutdown` 返回（正常排空完或二次信号/子进程崩溃取消 `runCtx`）后，按顺序 `w.Stop()` → `svc.Stop()` → `mgr.Stop(shutdownCtx)`（或 `client.Close()`）；
     - `nib server` 同步支持 `SIGINT` + `SIGTERM` 优雅退出。
- **严禁触碰的禁区**：
  - 严禁在 `gracefulCtx` 取消时提前取消 `w.Start` 心跳 context 或提前关闭 `svc` / `mgr`；
  - 严禁设置默认的优雅关机超时强制中断排空；
  - 严禁触碰 `nib/server`、`ProcessRegistryActor` 或 `TaskActor`。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Modify | `nib/daprhost/manager.go`、`nib/daprhost/process_unix.go`、`nib/daprhost/process_windows.go` | 为 `startManagedProcess` 挂载独立进程组 `SysProcAttr`（Unix `Setpgid: true` / Windows `CREATE_NEW_PROCESS_GROUP`），验证 `stopChildProcess` 干净回收 |
| Create | `cmd/nib/signals.go` | 两级信号监听器 `signalContexts(parent, sigCh)`：首次 `SIGINT`/`SIGTERM` 取消 `gracefulCtx`，二次信号取消 `forceCtx` |
| Modify | `cmd/nib/main.go` | `runMain` 改用双信号（`os.Interrupt`, `syscall.SIGTERM`）构造两级上下文注入 Cobra command |
| Modify | `cmd/nib/worker_cmd.go`、`cmd/nib/supervision.go` | 注入 `DaprShutdownPublisher`；排空期间保活心跳、`svc` 与 `mgr`；`daprhost` 异常崩溃时取消 `runCtx` 打断等待 |
| Create | `cmd/nib/worker_signal_test.go`、`nib/daprhost/process_group_test.go` | 覆盖进程组隔离、首次信号排空保活、排空完成退出、二次信号立即强退、`daprhost` 崩溃打断排空 |

---

## 3. 实施要点与验收门禁

1. 验收命令：
   - `go test -race ./nib/daprhost/... ./cmd/nib/...`
   - `go run ./cmd/nibboundary ./nib/...`
   - `go run ./scripts/check-go-quality.go`
