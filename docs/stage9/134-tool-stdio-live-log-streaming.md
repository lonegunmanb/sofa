# 分片 134：自定义工具 `stdout/stderr` 防切碎实时脱敏流、`EventToolShellOutput` 直推与 `StallWatchdog` 保活

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md)、[tool-out-of-band-ipc-and-stream-separation-design.md](./tool-out-of-band-ipc-and-stream-separation-design.md) §2（防线 5、7、8）、§4 以及前置分片 `133`。
> **前置依赖**：`133`（自定义工具带外结果信道 `SOFA_TOOL_RESULT_PATH` 与 `cappedBuffer` 底座）。

---

## 1. 目标与严格边界

在分片 `133` 将自定义工具（`go_tool` / `external_tool`）结构化返回值彻底迁移至带外信道 `SOFA_TOOL_RESULT_PATH` 后，容器或宿主机内自定义工具运行期间的 `stdout`/`stderr` 已彻底回归纯粹的人类可读日志流职责。本分片打通自定义工具 `stdout`/`stderr` 到 `nodeLogPipeline`（前端实时 `LogTable` 与归档 JSONL）及 `StallWatchdog` 的最后一公里：

1. **沙箱引擎流式执行接口（`internal/sandbox/runtime`）**：
   - 新增向后兼容的可选接口 `StreamingEngine`（`ExecStream`），在 `PodmanEngine`、`HostEngine` 与 `DispatchEngine` 中实现实时 `stdout`/`stderr` 分流回调，同时保留 `4 MiB` `cappedBuffer` 终态捕获以无损兼容未写 `SOFA_TOOL_RESULT_PATH` 的存量 `external_tool`；
2. **防跨块切碎密钥滑窗行组装器与 `2 MiB` 洪泛熔断（`internal/tool/runtime/stream.go`）**：
   - 独立组装 `stdout` 与 `stderr` 行（支持 `\n` 与 `\r` 进度条刷新），在单行达 `16 KiB` 强制切块时采用 **尾部密钥重叠滑窗（Sliding Holdback Window）** 杜绝跨 `Read`/切块边界的敏感凭据泄漏，并施加单次工具调用 `2 MiB` 实时日志推送总预算，防止失控死循环输出打爆 Dapr PubSub、WebSocket 与 `BlobStore`；
3. **零签名破坏的会话 `CallID` 上下文观察者与双重看门狗保活（`internal/session` + `internal/worker/runner`）**：
   - 通过 `toolruntime.WithToolOutputObserver(ctx, call.CallID, gates.EmitToolOutput)` 将正在执行的 `HostTool` 调用 `CallID` 与会话事件通道无侵入传递至 `Executor.Invoke`；
   - `GateController.EmitToolOutput` 自动刷新 `TouchActivity()` 并将行事件送入已由 `stampSessionEvent` 绑定好 `SessionRole`/`Round`/`SessionID`/`Model` 的回调链（`EventToolShellOutput`），同时触发 `RetryExecutor` 看门狗 `lastActivity` 刷新与 `daemon.nodeLogPipeline.Emit` 二次全局脱敏直推前端！

- **本分片禁止事项**：`action "tool"` 与 `trap "probe"` 属于节点会话外的确定性动作/探针（无 `RunTurn` 会话上下文），调用时 `ctx` 不携带会话观察者，静默跳过 `EventToolShellOutput` 推送；**严禁**触碰 `internal/actor/*`、`internal/server/*` 或 `web/*`（前端 `LogTable` 已原生渲染 `EventToolShellOutput` / `"tool_shell_output"`）。

---

## 2. 精确修改与新增文件清单

| 操作 | 相对路径 | 职责说明 |
| :---: | :--- | :--- |
| Modify | `internal/sandbox/runtime/spec.go` | 定义 `StreamingEngine` 可选接口（`ExecStream`） |
| Modify | `internal/sandbox/runtime/podman.go`、`host.go`、`dispatch.go` | `PodmanEngine`、`HostEngine`、`DispatchEngine` 实现 `ExecStream`（通过 `io.MultiWriter` 同时写入 `4 MiB` `cappedBuffer` 与实时流 `io.Writer`，既有 `Exec` 直接委托 `ExecStream(..., nil, nil)`） |
| Modify | `internal/sandbox/runtime/podman_test.go`、`host_test.go` | 单测 `HostEngine.ExecStream`、`PodmanEngine.ExecStream` 与 `DispatchEngine.ExecStream` 实时分块回调及 `WaitDelay` 超时回收 |
| Create | `internal/tool/runtime/stream.go` | `MaxStreamLineBytes`（`16 KiB`）、`MaxStreamTotalBytes`（`2 MiB`）、`ToolOutputObserver` Context 注入/提取、`redactingLineStreamer`（独立双通道、防跨块切碎密钥滑窗、预算熔断告警） |
| Create | `internal/tool/runtime/stream_test.go` | 专项单测：密钥字面量恰好横跨两次 `Write` 边界及横跨 `16 KiB` 强制切块边界时 100% 被脱敏、`\r` 进度条切分、`stdout`/`stderr` 并发写零串行拼接、`2 MiB` 洪泛预算精确截停并仅发 1 条截断提示 |
| Modify | `internal/tool/runtime/executor.go`、`executor_test.go` | 新增 `StreamingExecFunc` / `NewStreamingContainerExec(engine, containerName)`（自动探测 `StreamingEngine`，否则回退 `Engine.Exec`）；`Executor.Invoke` 从 `ctx` 读取观察者并在子进程运行期间实时发射已脱敏行，结束后 `Flush()` |
| Modify | `internal/session/gates.go`、`protocol_tools.go`、`runner.go` | `GateController.EmitToolOutput(callID, toolName, text string)`；在 `buildCustomToolHandlers`（`runner.go:772`）与 `WrapCustomTerminateHandler`（`protocol_tools.go:237`）中注入 `toolruntime.WithToolOutputObserver` |
| Modify | `internal/session/session_test.go`、`watchdog_test.go`（或新增 `tool_stream_test.go`） | 验证：① 自定义工具运行期间实时产出携带精确 `ToolCallID`、`ToolName`、`SessionRole`、`Round`、`SessionID`、`Model` 的 `EventToolShellOutput`；② 工具耗时超过 `StallTimeout`（如 `StallTimeout = 80ms`，工具每 `25ms` 输出一行共跑 `200ms`）时 `StallWatchdog` **绝不误判卡死中止** |
| Modify | `internal/worker/runner/worker_runner.go`、`internal/cli/{server_cmd,worker_cmd}.go` | `toolExecForContainer` 切换至支持流式透传的 `NewStreamingContainerExec`（保留既有 `ContainerExecFunc` 兼容测试注入） |

---

## 3. 保姆级实现细则

### 3.1 `StreamingEngine` 接口定义与 `io.MultiWriter` 双路复用（`internal/sandbox/runtime`）

1. 在 `internal/sandbox/runtime/spec.go` 中定义可选扩展接口（**不修改原 `Engine` 接口方法集**，确保仓库内所有手写 `mockSandboxEngine` 零编译破坏）：
   ```go
   // StreamingEngine is an optional extension implemented by PodmanEngine, HostEngine, and
   // DispatchEngine to stream live stdout/stderr chunks during Exec while still returning the
   // bounded ExecResult upon process completion.
   type StreamingEngine interface {
       Engine
       ExecStream(
           ctx context.Context,
           containerName, workDir string,
           command []string,
           env map[string]string,
           stdin io.Reader,
           stdoutStream, stderrStream io.Writer,
       ) (ExecResult, error)
   }
   ```
2. 在 `HostEngine.ExecStream` 与 `PodmanEngine.ExecStream`（经 `execCommandRunner` 支持可选 `stdoutStream, stderrStream io.Writer`）中：
   - 构造 `stdoutCap := newCappedBuffer(DefaultMaxCapturedStdioBytes)` 与 `stderrCap := newCappedBuffer(DefaultMaxCapturedStdioBytes)`；
   - 若 `stdoutStream != nil`，`cmd.Stdout = io.MultiWriter(stdoutCap, safeStreamWriter{w: stdoutStream})`（`safeStreamWriter.Write` 吞掉下游回调可能产生的任何错误并恒返 `len(p), nil`，确保日志回调异常绝不中断工具子进程执行！）；`stderr` 同理；
   - 原 `Exec(...)` 直接一行调用 `return e.ExecStream(ctx, containerName, workDir, command, env, stdin, nil, nil)`。

### 3.2 `redactingLineStreamer` 防跨块切碎密钥滑窗算法（`internal/tool/runtime/stream.go`）

这是本分片最核心的安全组件，必须严格按以下确定性状态机实现：

1. **常量与预算共享账本**：
   ```go
   const (
       MaxStreamLineBytes     = 16 << 10 // 单条 EventToolShellOutput 最大 16 KiB
       MaxStreamTotalBytes    = 2 << 20  // 单次工具调用实时流总预算 2 MiB
       maxSecretHoldbackBytes = 512      // 跨块防切碎滑窗最大保留字节数
       streamTruncatedNotice  = "[tool stdio stream truncated after 2 MiB]"
   )
   ```
   同一次工具调用的 `stdout` 与 `stderr` 两个 `redactingLineStreamer` 实例共享同一个带互斥锁的 `streamBudget`（追踪 `emittedBytes int64` 与 `noticeSent bool`）：一旦 `emittedBytes >= MaxStreamTotalBytes`，仅在首次超限时发射一条 `streamTruncatedNotice`，后续所有 `Write`/`Flush` 立即 `O(1)` 丢弃返回 `len(p), nil`（不再继续缓冲内存！）。
2. **行切分与跨块边界滑窗脱敏规则**：
   - 计算 `holdback := 0`：遍历本次调用的 `secrets`（已在 `Executor` 中按长度降序排列），取最长密钥长度 `maxLen`（忽略空串）；若 `maxLen > 1`，则 `holdback = min(maxLen-1, maxSecretHoldbackBytes)`；
   - 每次 `Write(p []byte)`：
     1. 若预算已耗尽，直接清空内部 `buf` 并返回 `len(p), nil`；
     2. 将 `p` 追加至本通道私有 `buf`（注意处理 `\r\n`：若上一块末尾恰好停在孤立 `'\r'` 且新块首字节为 `'\n'`，消费掉该 `'\n'` 不产生空行）；
     3. 循环查找最早出现的行分隔符（`'\n'` 或后跟非 `'\n'` 字节的 `'\r'`）：
        - 找到完整行 `rawLine`：因为完整行不会与下一行拼出单行密钥，直接执行 `clean := redactSecrets(sanitizeValidUTF8(rawLine), secrets)` 并提交给 `budget.Emit(clean)`；
        - 未找到行分隔符且 `len(buf) < MaxStreamLineBytes + holdback`：退出循环等待更多字节（注意：若 `buf` 末尾是 `'\r'`，也暂留等待下一块确认是否为 `\r\n`）；
        - 未找到行分隔符且 `len(buf) >= MaxStreamLineBytes + holdback`（超长无换行单行强制切块）：
          - 先对整个当前 `buf` 执行一次 `scrubbed := redactSecrets(string(buf), secrets)`；
          - **防切碎核心**：从 `scrubbed` 中仅切出前 `len(scrubbed) - holdback` 字节（按 UTF-8 字符边界微调不劈开多字节 Rune）发射，并将末尾剩余的 `holdback` 字节写回 `buf` 留待下一批字节拼接！这样即使一个密钥恰好卡在 `MaxStreamLineBytes` 切分点上，它也完整落在这 `holdback` 保留窗口内，绝不会被拦腰斩断漏出半截明文！
   - 子进程退出后调用 `Flush()`：将 `buf` 中剩余未换行尾部（若非空且预算未耗尽）执行 `redactSecrets(sanitizeValidUTF8(buf), secrets)` 后发射一次。

### 3.3 会话 `CallID` 观察者传递与看门狗联动（`internal/session`）

1. **`internal/tool/runtime/stream.go` Context 钩子**：
   ```go
   type ToolOutputChunk struct {
       CallID   string
       ToolName string
       Stream   string // "stdout" | "stderr"
       Text     string
   }

   type ToolOutputObserver func(chunk ToolOutputChunk)

   func WithToolOutputObserver(ctx context.Context, callID string, obs ToolOutputObserver) context.Context
   ```
   当 `Executor.Invoke` 检测到 `ctx` 中携带非空 `ToolOutputObserver` 时，为 `stdout` 与 `stderr` 创建共享 `2 MiB` `streamBudget` 的一对 `redactingLineStreamer`（其中 `stderr` 行若非空保持原文本输出，与内置 `bash` 工具 `EventToolShellOutput` 渲染体验对齐），传入流式执行器并在 `exec` 返回后立即 `Flush()`。
2. **`GateController.EmitToolOutput`（`internal/session/gates.go`）**：
   ```go
   // EmitToolOutput forwards a redacted live stdio line from an in-flight custom host tool as an
   // EventToolShellOutput session event and refreshes gate activity timestamps.
   func (g *GateController) EmitToolOutput(callID, toolName, text string) {
       if g == nil {
           return
       }
       g.TouchActivity()
       g.mu.Lock()
       cb := g.onEvent
       g.mu.Unlock()
       if cb == nil {
           return
       }
       cb(runtime.Event{
           TimestampUnixNano: g.now().UnixNano(),
           Kind:              runtime.EventToolShellOutput,
           ToolCallID:        callID,
           ToolName:          toolName,
           Text:              text,
       })
   }
   ```
3. **两处 Handler 包装点（共 6 行改动，零破坏存量签名）**：
   - `internal/session/runner.go:772`（`buildCustomToolHandlers` 普通业务自定义工具分支）：
     ```go
     obsCtx := toolruntime.WithToolOutputObserver(ctx, call.CallID, func(chunk toolruntime.ToolOutputChunk) {
         gates.EmitToolOutput(chunk.CallID, chunk.ToolName, chunk.Text)
     })
     return exec.Handler(bindingCopy)(obsCtx, call)
     ```
   - `internal/session/protocol_tools.go:237`（`WrapCustomTerminateHandler` 自定义终止工具分支）：
     同样用 `obsCtx := toolruntime.WithToolOutputObserver(...)` 调用 `exec.Invoke(obsCtx, binding, call.ArgumentsJSON)`。

---

## 4. 必测用例矩阵与验收命令

### 4.1 Tier 1 必测功能与安全对抗用例

1. **跨块/跨切分点密钥防切碎脱敏测试（`stream_test.go`）**：
   - 将密钥 `"ghp_SUPER_SECRET_TOKEN_0123456789"` 故意拆成 `"prefix ghp_SUPER_"` 与 `"SECRET_TOKEN_0123456789 suffix\n"` 两次 `Write` 喂入，断言输出为 `"prefix [REDACTED] suffix"`；
   - 构造 `16 KiB - 10` 字节填充字符 + 上述 33 字节密钥 + 后续字符（无换行符，迫使在密钥正中间触发 `16 KiB` 强制切块），断言滑窗机制完整捕获并脱敏该密钥，发射的所有分片拼接后 **零字节明文密钥残留**，且多字节中文 UTF-8 字符不被劈成乱码 ``。
2. **`2 MiB` 实时流洪泛熔断测试（`stream_test.go`）**：
   - 连续向 `stdout` 与 `stderr` 写入 `10 MiB` 日志行，断言回调累计接收文本字节严格 `<= 2 MiB + len(streamTruncatedNotice)`，且恰好只收到 **1 条** `[tool stdio stream truncated after 2 MiB]` 告警，`Write` 全程无报错。
3. **会话事件归属与 `StallWatchdog` 保活联调测试（`internal/session`）**：
   - 执行一个边往 `stdout`/`stderr` 分批打印进度、边把最终结果写进 `SOFA_TOOL_RESULT_PATH` 的真实 `go_tool` / `external_tool`：断言 `OnEvent` 实时收到多条 `Kind == EventToolShellOutput` 事件，且每条事件的 `ToolCallID`、`ToolName`、`SessionRole`、`Round`、`SessionID`、`Model` 字段全部精确填充；
   - 设置极短 `StallTimeout = 80ms`，让自定义工具每 `20ms` 打印一行进度共运行 `180ms`，断言会话顺利完成且未触发 `Abort`。

### 4.2 必测验收命令清单

```powershell
# 1. 格式与静态检查
gofmt -s -w .
go vet ./...

# 2. 流式脱敏、会话看门狗与全仓 Tier 1 回归测试
go test ./internal/sandbox/runtime/... ./internal/tool/runtime/... ./internal/session/... ./internal/worker/runner/... ./internal/worker/daemon/... -count=1 -v
go test ./... -count=1

# 3. Tier 2 真实容器流式输出端到端联调
go test -tags=integration ./internal/tool/runtime/... ./internal/worker/runner/... -run "Test.*(ToolStream|OutOfBand)" -count=1 -v
```
