# Stage 5 P0 Bugfix：Harness 插件可观测性补齐与通用防卡死机制（4 个可并行子任务）

> **优先级**：**P0（最高优先级，消除 `sofa-harness-copilot` 与 `sofa-harness-agy` 静默黑盒与无限期卡死）**
> **编号**：`bugfix-harness-observability-and-hang-prevention`
> **适用前置**：`038`–`048a`（已合入 `main`）
> **并行规划指引（给 `worker.plan_slices` / 自举规划 Agent）**：
> 本蓝图已按文件所有权严格拆分为 **4 个零冲突、可完全并行执行的独立子切片**：
> 1. `bugfix-harness-a-plugin-log-capture`（插件 `stderr`/`hclog` 持久落盘与警告透传）
> 2. `bugfix-harness-b-default-stall-timeout`（`sofa server` 启用默认 `StallTimeout` 与 CLI/Env 配置）
> 3. `bugfix-harness-c-bounded-session-close`（宿主 `sess.Close` 硬超时 + `copilot` 插件 `Stop()` 限时兜底）
> 4. `bugfix-harness-d-watchdog-turn-cancel`（`StallWatchdog` 在 `Abort` 超时后强制取消单轮 `turnCtx`）
>
> **四个子任务修改的文件集合严格互不相交**，规划器可直接拆成 4 个并行 `workers`（或在 `parallelism >= 4` 时并发执行），无合并冲突风险。每个子任务都必须严格遵循 Red → Green TDD 与 `AGENTS.md` 规范。

---

## 0. 背景与共同根因总览

在真实自举运行中，`sofa-harness-agy`（`047` QC 阶段）与 `sofa-harness-copilot`（`048b` Work 收尾阶段）均出现过超过 14–17 分钟无日志、无进度、无法自愈的卡死现象。代码审计定位到宿主侧与插件边界存在 4 个共同机制缺陷：

| 子任务 | 问题现象 | 精确代码位置 | 修复目标 |
| :--- | :--- | :--- | :--- |
| **A** | 插件崩溃/卡死时无任何 `stderr`/SDK 日志可查 | `internal/harness/runtime/client.go:97-116`（默认 `hclog.NewNullLogger()` 且未接 `SyncStderr`）；`internal/worker/runner/host_launcher.go:90`、`internal/worker/runner/types.go:217` 未传 `Logger` | 落盘每轮插件诊断日志到持久路径（不随 `execRoot` 销毁），并将关键 `WARN`/`ERROR` 行截断脱敏后透传为 `EventSessionWarning` |
| **B** | 看门狗 `StallWatchdog` 在真实 `sofa server` 中从未启用 | `internal/cli/server_cmd.go:299-302, 456-459` 未设置 `RunDefaults.StallTimeout`（零值 `0`），导致 `internal/session/watchdog.go:202` `if opts.StallTimeout > 0` 跳过启动 | 为 `RunDefaults.StallTimeout` 设定生产默认值 `10m`（及 `WatchdogCheckInterval = 1s`），支持 `--stall-timeout` / `SOFA_STALL_TIMEOUT` 覆盖 |
| **C** | `RunTurn` 已输出最终结果，但清理阶段永久挂起，连外层 `pluginClient.Kill()` 也走不到 | `internal/session/runner.go:155, 259` 调用无超时的 `sess.Close(context.Background())`；`plugins/sofa-harness-copilot/internal/server/server.go:738-759` 中 `Disconnect()`/`Stop()` 无超时 | 宿主 `sess.Close` 加 `10s` 硬超时，超时即放行交由 `handle.Close()` 强杀进程树；`copilot` 插件 `cleanupManagedSession` 加超时兜底 |
| **D** | 即使开启看门狗，插件死锁时 `AbortTurn` 超时后主协程 `RunTurn` 的 `stream.Recv()` 仍永不返回 | `internal/session/watchdog.go:244-255` 只对 `sess.Abort` 设了 5s 超时，未取消传给 `sess.RunTurn` 的 `ctx` | 为单轮 `RunTurn` 派生可取消 `turnCtx`，看门狗触发 `Abort` 并经宽限期后若仍未返回则主动 `cancelTurn()` 强制脱困 |

---

## 子任务 A：`bugfix-harness-a-plugin-log-capture`（插件 `stderr`/`hclog` 持久落盘与警告透传）

### A.1 独占文件清单（严禁越界修改 B/C/D 独占文件）
- `internal/harness/runtime/client.go`
- `internal/harness/runtime/client_test.go`
- `internal/worker/runner/types.go`
- `internal/worker/runner/host_launcher.go`
- `internal/worker/runner/host_launcher_test.go`
- `internal/worker/runner/worker_runner.go`（仅修改 `runWorkAttempt` / `runQCRound` 构造 `SessionLaunchRequest` 及构建日志 sink 的辅助函数）
- 新增：`internal/worker/runner/plugin_log_sink.go` 与 `internal/worker/runner/plugin_log_sink_test.go`

### A.2 保姆级设计契约
1. **`internal/harness/runtime/client.go`**：
   - 在 `OpenerOptions` 中新增可选字段：
     ```go
     type OpenerOptions struct {
         Logger       hclog.Logger
         SyncStderr   io.Writer // 透传至 plugin.ClientConfig.SyncStderr（若非 nil）
         StartTimeout time.Duration
         RuntimeBin   string
     }
     ```
   - 在 `baseClientConfig(opts OpenerOptions)` 中：
     - 若 `opts.SyncStderr != nil`，设置 `cfg.SyncStderr = opts.SyncStderr`；
     - 若 `opts.Logger != nil`，使用 `opts.Logger`；否则保持默认 `hclog.NewNullLogger()`（不破坏现有单元测试静默行为）。
2. **`internal/worker/runner/plugin_log_sink.go`（新建）**：
   - 实现 `newPluginLogSink(logPath string, onWarn func(line string)) (*pluginLogSink, error)`：
     - 将每轮插件诊断日志写入**持久文件**，路径位于 `filepath.Join(baseTempRoot, "plugin-logs", sanitizePathSegment(req.RunID, "run"), fmt.Sprintf("%s-e%d-%s-r%d.log", sanitizeNodeDirSegment(req.NodeAddr), req.Epoch, phase, round))`；
     - **关键**：该路径位于 `execRoot` **之外**，因此 `defer os.RemoveAll(execRoot)` **不会**删除插件诊断日志，事后随时可查！
     - 提供 `Logger() hclog.Logger`（使用 `hclog.New(&hclog.LoggerOptions{Name: "plugin", Output: file, Level: hclog.Debug, DisableTime: false})`）与 `StderrWriter() io.Writer`（安全并发写入该文件，并对包含 `ERROR`/`WARN`/`Traceback`/`panic`/`fatal`（大小写不敏感）的行，做单行长度截断（<= 512 字节）与基础敏感词占位（如 `sk_`, `Bearer `, `ghp_`, `api_key=`）后回调 `onWarn`，且节流/上限每轮最多透传 50 条避免刷屏）；
     - 提供 `Close() error` 关闭文件句柄（必须在 `handle.Close()` 之后调用，避免句柄泄漏）。
3. **`internal/worker/runner/types.go` & `host_launcher.go` & `worker_runner.go`**：
   - 在 `SessionLaunchRequest` 中新增可选字段 `PluginLogger hclog.Logger` 与 `PluginStderr io.Writer`；
   - `HostSessionLauncher.Launch`（`host_launcher.go:86-91`）与 `ContainerSessionLauncher.Launch`（`types.go:217-220`）均将 `req.PluginLogger`、`req.PluginStderr` 透传到 `harnessruntime.OpenerOptions`；
   - `WorkerRunner.runWorkAttempt` 与 `WorkerRunner.runQCRound` 创建 `pluginLogSink`（将 `onWarn` 转为 `harnessruntime.Event{Kind: EventSessionWarning, SessionRole: phase, Round: round, Text: line}` 发给 `req.OnEvent`），在 `defer` 中于 `handle.Close()` 之后 `sink.Close()`。

### A.3 强制 TDD 测试用例
1. `internal/harness/runtime/client_test.go`：验证 `baseClientConfig` 在传入 `Logger` 与 `SyncStderr` 时正确装配到 `*plugin.ClientConfig`，未传入时保持 `NewNullLogger()`。
2. `internal/worker/runner/plugin_log_sink_test.go`：
   - 验证写入的 `stderr` 与 `hclog` 内容真实落盘，且不随模拟的 `execRoot` 删除而消失；
   - 验证含 `ERROR` / `Traceback` 的行触发 `onWarn` 回调，且单行超长被截断、包含 `Bearer secret123` 时被脱敏；
   - 验证超过 50 条告警后不再继续触发 `onWarn`（防事件风暴），但文件仍完整落盘。
3. `internal/worker/runner/host_launcher_test.go`：验证 `HostSessionLauncher.Launch` 透传 `PluginLogger` / `PluginStderr` 后，子进程打印的 `stderr` 可被捕获到 `PluginStderr`。

---

## 子任务 B：`bugfix-harness-b-default-stall-timeout`（生产默认 `StallTimeout` 与服务端配置）

### B.1 独占文件清单（严禁越界修改 A/C/D 独占文件）
- `internal/server/server.go`
- `internal/server/handlers.go`（如需在 `StartRun` 兜底默认 `StallTimeout`）
- `internal/cli/server_cmd.go`
- 新增或扩展：`internal/cli/server_cmd_test.go`、`internal/server/stall_timeout_test.go`

### B.2 保姆级设计契约
1. **默认常量定义**（`internal/server/server.go`）：
   ```go
   const (
       DefaultStallTimeout          = 10 * time.Minute
       DefaultWatchdogCheckInterval = 1 * time.Second
   )
   ```
   - 说明：`10m` 足以覆盖慢推理模型（如 `gemini-4-neon` / `deepseek-v4.1` 长思考）单次无流式输出窗口，同时在真实卡死时能在 10 分钟内自动触发看门狗 `Abort` + `Resume` 自愈，不再出现无限期挂起。
2. **`internal/cli/server_cmd.go`**：
   - 在 `serverFlags` / CLI 配置中新增 `--stall-timeout`（`time.Duration`，默认读取环境变量 `SOFA_STALL_TIMEOUT`，若未设置则默认 `server.DefaultStallTimeout` = `10m`；允许显式传 `0` 关闭看门狗以兼容特殊调试场景，负数则直接返回参数校验错误）。
   - 在 `--dev` 模式（`server_cmd.go:299-302`）与生产模式（`server_cmd.go:456-459`）构造 `server.RunStartDefaults` 时，**同时注入**：
     ```go
     RunDefaults: server.RunStartDefaults{
         RequiredArch:          platform.Key(),
         TargetPlatform:        &platform,
         StallTimeout:          cfg.StallTimeout,
         WatchdogCheckInterval: server.DefaultWatchdogCheckInterval,
     },
     ```
3. **检查 `handlers.go` 透传链路**：
   - 确认 `internal/server/handlers.go:584-585` 已将 `s.cfg.RunDefaults.StallTimeout` 与 `WatchdogCheckInterval` 传给 `RunActor.StartRun` -> `NodeActor.StartOrResume` -> `WorkerDaemon` -> `WorkerRunner`。若中间任一环节漏传（请开发前逐跳 grep 验证），在本子任务中一并补齐。

### B.3 强制 TDD 测试用例
1. `internal/cli/server_cmd_test.go`：
   - 未传 `--stall-timeout` 且未设 `SOFA_STALL_TIMEOUT` 时，解析结果为 `10 * time.Minute`；
   - 设置 `SOFA_STALL_TIMEOUT=3m` 时解析为 `3 * time.Minute`；
   - 显式 `--stall-timeout=0` 允许禁用（结果为 `0`）；
   - 传 `--stall-timeout=-1s` 或非法时长字符串时快速失败报错。
2. `internal/server/stall_timeout_test.go`：
   - 验证 `RunStartDefaults` 中的 `StallTimeout` 与 `WatchdogCheckInterval` 在 `POST /api/v1/runs` 启动 run 时完整透传到后端 `StartRunReq`。

---

## 子任务 C：`bugfix-harness-c-bounded-session-close`（宿主 `sess.Close` 硬超时 + Copilot `Stop()` 兜底）

### C.1 独占文件清单（严禁越界修改 A/B/D 独占文件）
- `internal/session/runner.go`
- 新增：`internal/session/close_timeout_test.go`（独立测试文件，避免与子任务 D 冲突）
- `plugins/sofa-harness-copilot/internal/server/server.go`
- `plugins/sofa-harness-copilot/internal/server/server_test.go`

### C.2 保姆级设计契约
1. **宿主侧 `internal/session/runner.go`**：
   - 新增包级默认常量 `defaultSessionCloseTimeout = 10 * time.Second`；
   - 在 `WorkSessionConfig` 与 `QCSessionConfig` 中新增可选字段 `SessionCloseTimeout time.Duration`（`<= 0` 时使用 `defaultSessionCloseTimeout`）；
   - 封装辅助函数 `closeSessionBounded(sess runtime.Session, timeout time.Duration, onEvent func(runtime.Event), role string, round int, model string)`：
     - 创建 `closeCtx, cancel := context.WithTimeout(context.Background(), timeout)` 并 `defer cancel()`；
     - 在独立 goroutine 中调用 `sess.Close(closeCtx)`，主协程 `select` 等待完成或 `<-closeCtx.Done()`（防止底层 mock 或阻塞型 gRPC client 无视 ctx 取消而永久卡住！）；
     - 若超时或返回错误，通过 `onEvent` 发射一条 `runtime.EventSessionWarning`（含 `"session close timed out"` / 错误详情），随后**立即返回**，让外层 `WorkerRunner` 的 `handle.Close()`（`pluginClient.Kill()`）无条件清理子进程树，且**绝不覆盖**已成功的 `WorkResult` / `QCResult`。
   - 将 `RunWorkPhase`（`runner.go:154-156`）和 `RunQCPhase`（`runner.go:258-260`）中的 `defer sess.Close(context.Background())` 全部替换为 `closeSessionBounded(...)`。
2. **Copilot 插件侧 `plugins/sofa-harness-copilot/internal/server/server.go`**：
   - 在 `cleanupManagedSession(managed *managedSession)`（第 738–759 行）中，新增可测超时常量 `defaultSDKStopTimeout = 5 * time.Second`（或可注入字段 `stopTimeout`）：
   - 将 `cur.Disconnect()` 与 `managed.client.Stop()` 分别包装在带超时的 goroutine `select` 中；若 `Stop()` 在 5 秒内未返回（例如 Windows 上 `copilot-runtime.exe` 管道未关闭），返回超时错误而非永久阻塞 `CloseSession` RPC。

### C.3 强制 TDD 测试用例
1. `internal/session/close_timeout_test.go`：
   - **Work 阶段**：构造一个 `Close(ctx)` 永远阻塞（无视 `ctx.Done()`）的 fake `Session`，设置 `SessionCloseTimeout: 50 * time.Millisecond`，验证 `RunWorkPhase` 在 ~50ms 内返回**成功结果**（`WorkResult` 完整保留），且收到 `EventSessionWarning` 告警事件。
   - **QC 阶段**：同上，验证 `RunQCPhase` 在 `Close` 永久阻塞时于 ~50ms 内返回正确 `QCVerdict` 并记录告警事件。
2. `plugins/sofa-harness-copilot/internal/server/server_test.go`：
   - 构造 `Stop()` 永久阻塞的 fake `sdkClient`，验证 `CloseSession` 在设定的 `stopTimeout` 内返回带错误信息的 `CloseSessionResponse` 而非死锁。

---

## 子任务 D：`bugfix-harness-d-watchdog-turn-cancel`（看门狗触发 `Abort` 超时后强制取消单轮 `turnCtx`）

### D.1 独占文件清单（严禁越界修改 A/B/C 独占文件）
- `internal/session/watchdog.go`
- 新增：`internal/session/watchdog_cancel_test.go`（独立测试文件，避免与子任务 C 冲突）

### D.2 保姆级设计契约
1. **现状缺陷**：
   - 在 `internal/session/watchdog.go:177-260` 的 `runSingleTurnWithWatchdog` 中：
     - 看门狗协程发现 `time.Since(lastActivity) >= opts.StallTimeout` 后，调用 `sess.Abort(abortCtx)`（5s 超时）；
     - 但主协程调用 `sess.RunTurn(ctx, prompt, wrappedEvent)` 时传入的是**外层 `ctx`**。如果插件进程事件循环卡死导致 `Abort` 失败或插件根本不发送 `TurnResult`，`RunTurn` 的 `stream.Recv()` 会永远阻塞，`RunTurnWithRetryAndWatchdog` 永远走不到第 145 行的 `if stalled { sess.Resume(ctx); ... }` 自愈分支！
2. **修复方案**：
   - 在 `WatchdogTurnOptions` 中新增可选字段 `AbortGracePeriod time.Duration`（默认 `2 * time.Second`，测试可设为 `20 * time.Millisecond`）；
   - 在 `runSingleTurnWithWatchdog` 中派生单轮上下文：
     ```go
     turnCtx, cancelTurn := context.WithCancel(ctx)
     defer cancelTurn()
     ```
     并将 `turnCtx` 传入 `sess.RunTurn(turnCtx, prompt, wrappedEvent)`；
   - 看门狗超时触发时：
     1. 置 `stalled.Store(true)`；
     2. 调用带超时（`min(5s, abortTimeout)`）的 `sess.Abort(abortCtx)`，让健康插件有机会优雅终止并刷新尾部状态；
     3. 等待 `AbortGracePeriod`（监听 `stopWatch` / `ctx.Done()`，若 `RunTurn` 已提前返回则立刻退出）；
     4. 若宽限期结束 `turnFinished.Load()` 仍为 `false`，立即调用 `cancelTurn()`，强行中断 gRPC `RunTurn` 流，使 `RunTurn` 返回错误并进入外层 `if stalled` 的双屏障 + `sess.Resume(ctx)` 自愈循环！
   - 注意外层 `RunTurnWithRetryAndWatchdog` 第 141 行判断的是 `if ctx.Err() != nil`（父 `ctx`），因此取消子 `turnCtx` **不会**误判为外层任务被取消，而是精准进入 `if stalled` 自愈路径！

### D.3 强制 TDD 测试用例
1. `internal/session/watchdog_cancel_test.go`：
   - **核心 Red → Green 用例（`TestWatchdog_CancelsTurnCtxWhenAbortIgnoresStall`）**：
     - 构造一个 fake `Session`：
       - 第 1 轮 `RunTurn(turnCtx, ...)` 既不发任何事件、也不响应 `Abort()`（模拟插件死锁），仅在 `<-turnCtx.Done()` 时返回 `turnCtx.Err()`；
       - `Abort()` 直接返回 `errors.New("abort rpc timeout")`（或阻塞至 `abortCtx.Done()`）；
       - `Resume()` 成功；第 2 轮 `RunTurn` 正常返回成功结果。
     - 配置 `StallTimeout: 30ms`, `AbortGracePeriod: 20ms`, `LifecycleRetries: 1`。
     - 断言 `RunTurnWithRetryAndWatchdog` 在 < 500ms 内完成自动恢复并返回第 2 轮结果（修复前此处将永久死锁超时！）。
   - **优雅终止优先用例（`TestWatchdog_GracefulAbortReturnsBeforeHardCancel`）**：
     - 构造正常响应 `Abort()` 的 fake `Session`，验证 `RunTurn` 在 `AbortGracePeriod` 内通过 `Abort()` 优雅返回，不误触发提前 `cancelTurn()`。
   - **父 `ctx` 取消语义保持用例**：
     - 外层 `ctx` 被主动取消时，直接返回 `context.Canceled` 且不触发 `Resume()`。

---

## 汇总验收门禁（全部 4 个子任务合入后）

- `gofmt -l .` 输出为空
- `go vet ./...` 零告警
- `go test ./... -count=1` 全部通过（含 `plugins/sofa-harness-copilot` 子模块测试：`go -C plugins/sofa-harness-copilot test ./... -count=1`）
- 端到端冒烟：在 `sofa server --dev` 下运行一个节点，验证 `.sofa-dev-state/worker-tmp/plugin-logs/<run_id>/` 下生成了非空的插件日志文件。
