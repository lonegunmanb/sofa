# 分片 134：自定义工具 `stdout/stderr` 防切碎实时脱敏流、`EventToolShellOutput` 直推与 Work/QC 双阶段观测对齐

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md)、[tool-out-of-band-ipc-and-stream-separation-design.md](./tool-out-of-band-ipc-and-stream-separation-design.md) §2（防线 5、7、8）、§4 以及前置分片 `133`。
> **前置依赖**：`133`（自定义工具带外结果信道 `SOFA_TOOL_RESULT_PATH`、`4 MiB + 1` `cappedBuffer` 与 `ExecutorOptions.Redactor` 底座）。

---

## 1. 目标与严格边界

在分片 `133` 将自定义工具（`go_tool` / `external_tool`）结构化返回值彻底迁移至带外信道 `SOFA_TOOL_RESULT_PATH` 后，容器或宿主机内自定义工具运行期间的 `stdout`/`stderr` 已彻底回归纯粹的人类可读日志流职责。本分片以**零接口签名破坏、零前端修改**的方式，打通自定义工具 `stdout`/`stderr` 到 `nodeLogPipeline`（前端实时 `LogTable` 与归档 JSONL）及 Work/QC 双阶段会话观测的最后一公里：

1. **统一 `internal/redact.Redactor` 流式防切碎脱敏内核（`internal/redact/redactor.go`）**：
   - 在 `Redactor` 上保存已按长度降序排好序的 `patterns []string` 与 `maxPatternLen int`，暴露 `MaxPatternLen() int`、`Merge(extraSecrets []string) *Redactor` 与 **`ScrubStreamChunk(raw []byte, maxHoldback int) (emitted string, remaining []byte)`**；
   - 彻底解决三大安全与稳定性问题：
     1. 完整支持 800–2048 字节长 JWT（含 Base64/URL 编码膨胀至 3–4 KiB）、多行 PEM 私钥及节点级 `sensitive = true` HCL 输入变量（滑窗上限提升至 **`8192` 字节 = `MaxStreamLineBytes / 2`**）；
     2. 切分永远在**原始字节 `raw`** 上进行（杜绝 `len(scrubbed) - holdback < 0` 负索引 Panic 与劈碎 `"[redacted]"`）；
     3. UTF-8 边界回退严格限定 `k ∈ [1, 3]` 且仅在确属合法跨界 Rune 时微调（防连续 `0x80` 二进制字节死循环）；慢路径跨界沿 `patterns` 从 `0` 左向右贪心步进，与 `strings.Replacer` 100% 同构。
2. **零签名破坏的 `StreamingEngine` + `ctx` 流透传（`internal/sandbox/runtime`）**：
   - 新增可选接口 `StreamingEngine`（`ExecStream`）与上下文传递钩子 `WithExecOutputStreams(ctx, stdoutW, stderrW)` / `ExecOutputStreamsFromContext(ctx)`；
   - `NewPodmanContainerExec` 自动探测 `StreamingEngine` 并从 `ctx` 取出流 `Writer` 调用 `ExecStream`——**`ToolExecFactory`、`cli/{server_cmd,worker_cmd}.go` 与 `withHostDeviceEnv` 一行不改**，完整保住宿主机 `CUDA_VISIBLE_DEVICES` GPU 租约隔离！
3. **对齐前端 `DELTA_KINDS` 契约的批内合并行组装器与双上限熔断（`internal/tool/runtime/stream.go`）**：
   - 完整行（遇 `\n` 或独立 `\r`）、非空 `Flush()` 尾部与截断告警**末尾必须保留 `"\n"`**（严格对齐 `web/src/lib/logStream.ts:24,178-192` 的 `DELTA_KINDS` 闭合行契约，防止 UI 粘成单行）；仅无换行超 `16 KiB` 强制切块省略尾 `"\n"`；
   - 同一次 `Write(p)` 切出并逐行脱敏后的所有完整行在 `<= 16 KiB` 内**合并为单条多行事件**发射，配合共享 `streamBudget` 的 **`MaxStreamTotalBytes = 2 << 20` 与 `MaxStreamEvents = 2048` 双上限熔断**，彻底根治 `yes ""` 零字节绕过预算与百万级同步 Dapr `PublishEvent` RPC 洪泛 DoS。
4. **Work & QC 双阶段对称接入与活动时间戳推进（`internal/session`）**：
   - 修复 `RunQCPhase`（`internal/session/runner.go:315-318`）构造 `GateController` 时未绑定 `OnEvent` 的既有遗漏，使 QC 自定义工具与 Work 自定义工具对称流式发射 `EventToolShellOutput`；
   - `GateController.EmitToolOutput` 同步推进 `g.TouchActivity()`（`g.LastActivity()`）并将事件发往已由 `stampSessionEvent` 盖章的 `g.onEvent`（注：`watchdog.go:251-254` 的 `ActiveHostToolCalls() > 0` 本已豁免活跃宿主工具被看门狗中止，本分片不伪造假阳性超时测试，而是用可控时钟 `GateControllerConfig.Now` 精确断言 `gates.LastActivity()` 随每次流式输出推进）。

- **本分片禁止事项**：`action "tool"` 与 `trap "probe"` 不携带会话观察者，静默跳过 `EventToolShellOutput` 推送；**严禁**触碰 `internal/actor/*`、`internal/server/*`、`internal/cli/*`、`internal/worker/runner/types.go` 或 `web/*`。

---

## 2. 精确修改与新增文件清单

| 操作 | 相对路径 | 职责说明 |
| :---: | :--- | :--- |
| Modify | `internal/redact/redactor.go`、`redactor_test.go` | 保存 `patterns` 与 `maxPatternLen`，新增 `MaxPatternLen()`、`Merge(extraSecrets []string)` 与 `ScrubStreamChunk(raw []byte, maxHoldback int) (string, []byte)` 及全边界单测（含长 JWT 连续重复不 Panic、二进制 `0x80` 不死循环、跨界慢路径与 `Scrub` 逐字节一致） |
| Modify | `internal/sandbox/runtime/spec.go` | 定义 `StreamingEngine` 可选接口（`ExecStream`）与 `WithExecOutputStreams` / `ExecOutputStreamsFromContext` |
| Modify | `internal/sandbox/runtime/podman.go`、`host.go`、`dispatch.go` | `PodmanEngine`、`HostEngine`、`DispatchEngine` 实现 `ExecStream`（经 `io.MultiWriter` 同时写入 `4 MiB + 1` `cappedBuffer` 与 `safeStreamWriter`；既有 `Exec` 委托 `ExecStream(..., nil, nil)`） |
| Modify | `internal/sandbox/runtime/podman_test.go`、`host_test.go` | 单测 `HostEngine.ExecStream`、`PodmanEngine.ExecStream` 与 `DispatchEngine.ExecStream` 实时分块回调与 `WaitDelay` 回收 |
| Create | `internal/tool/runtime/stream.go` | `MaxStreamLineBytes`（`16 KiB`）、`MaxStreamTotalBytes`（`2 MiB`）、`MaxStreamEvents`（`2048`）、`maxSecretHoldbackBytes`（`8192`）、`ToolOutputObserver` Context 钩子与 `redactingLineStreamer`（批内合并、双上限熔断、尾 `\n` 契约） |
| Create | `internal/tool/runtime/stream_test.go` | 专项单测：密钥横跨两次 `Write`、长 JWT（>1 KiB + Base64 膨胀）连续重复触发 `16 KiB` 切块零 Panic、二进制 `0x80` 零死循环、`yes ""` 空行触发 `2048` 事件熔断、批内多行合并、带尾 `\n` 与 `logStream.ts` 契约对齐 |
| Modify | `internal/tool/runtime/executor.go`、`executor_test.go` | `NewPodmanContainerExec` 自动探测 `StreamingEngine` + `ExecOutputStreamsFromContext(ctx)`；`Executor.Invoke` 从 `ctx` 读取观察者，通过 `sandboxruntime.WithExecOutputStreams` 挂载 `stdout`/`stderr` 双流并在结束后 `Flush()` |
| Modify | `internal/session/gates.go`、`protocol_tools.go`、`runner.go` | `GateController.EmitToolOutput(callID, toolName, text string)`；`RunQCPhase`（`runner.go:315-355`）补齐 `forwardEvent` → `stampSessionEvent` 延迟绑定；`buildCustomToolHandlers`（`runner.go:772`）与 `WrapCustomTerminateHandler`（`protocol_tools.go:237`）注入 `toolruntime.WithToolOutputObserver` |
| Create | `internal/session/tool_stream_test.go` | 验证 Work 与 **QC 双阶段**自定义工具均实时产出带完整 `ToolCallID`/`ToolName`/`SessionRole`/`Round`/`SessionID`/`Model` 与尾 `\n` 的 `EventToolShellOutput`；注入可控时钟 `Now` 断言 `gates.LastActivity()` 随每次 `EmitToolOutput` 实时推进 |

---

## 3. 保姆级实现细则

### 3.1 `internal/redact/redactor.go` 内聚 `ScrubStreamChunk` 精确算法

在 `Redactor` 结构体补充 `patterns []string`（`New` 中已按字节长度严格降序排好）与 `maxPatternLen int`（`len(patterns[0])`，空集为 `0`），新增方法：
1. **`MaxPatternLen() int`**：空接收者返回 `0`，否则返回 `r.maxPatternLen`。
2. **`Merge(extraSecrets []string) *Redactor`**：若 `len(extraSecrets) == 0` 直接返回 `r`；否则将 `r.patterns`（原已派生模式）与 `derivePatterns(extra)` 合并去重、按长度降序重建 `Redactor`（确保节点级 `sensitive` 变量与本次工具 `EnvRefs` 合并后长模式优先匹配）。
3. **`ScrubStreamChunk(raw []byte, maxHoldback int) (emitted string, remaining []byte)`**：
   - 计算 `holdback := min(r.MaxPatternLen()-1, maxHoldback)`；
   - 若 `r == nil || r.replacer == nil || holdback <= 0`：用下方有界 UTF-8 微调求 `cut := utf8SafeCutBefore(raw, len(raw))`（无密钥时整段直出，不留死尾）；
   - 若 `len(raw) <= holdback`：直接返回 `"", slices.Clone(raw)`；
   - 计算候选切点 `cut := utf8SafeCutBefore(raw, len(raw)-holdback)`，其中 **`utf8SafeCutBefore(b []byte, limit int) int` 严禁无界回退**：
     ```go
     func utf8SafeCutBefore(b []byte, limit int) int {
         if limit <= 0 || limit >= len(b) {
             return limit
         }
         // 最多回看 utf8.UTFMax-1 (3) 字节；仅当确属横跨 limit 的合法多字节 UTF-8 字符时才回退，
         // 彻底杜绝非 UTF-8 二进制流（如连续 0x80）导致 cut 退到 0 引发死循环。
         for k := 1; k < utf8.UTFMax && k <= limit; k++ {
             r, size := utf8.DecodeRune(b[limit-k:])
             if r != utf8.RuneError && limit-k+size > limit {
                 return limit - k
             }
         }
         return limit
     }
     ```
   - **快路径（99.9%+ 命中）**：
     ```go
     rawStr := string(raw)
     full := r.Scrub(rawStr)
     left := r.Scrub(rawStr[:cut])
     right := r.Scrub(rawStr[cut:])
     if full == left+right {
         // 关键：remaining 必须是未脱敏的原始字节 raw[cut:]，绝不能返回 right！
         return left, slices.Clone(raw[cut:])
     }
     ```
   - **慢路径（存在匹配恰好横跨 `cut`）**：
     从 `idx := 0` 开始用 `r.patterns`（已按长度降序排序）做与 `strings.Replacer` 完全同构的左向右贪心步进，直到首个 `idx >= cut`：
     ```go
     idx := 0
     for idx < cut {
         matchedLen := 0
         for _, pat := range r.patterns {
             if len(pat) <= len(rawStr)-idx && rawStr[idx:idx+len(pat)] == pat {
                 matchedLen = len(pat)
                 break
             }
         }
         if matchedLen > 0 {
             idx += matchedLen
         } else {
             idx++
         }
     }
     return r.Scrub(rawStr[:idx]), slices.Clone(raw[idx:])
     ```
     性质证明：因 `idx` 起始为 `0` 且循环终止条件为 `idx >= cut > 0`，`idx` 必落在 `[cut, len(raw)]`，`remaining = raw[idx:]` 长度严格小于 `len(raw)`（单调递减绝不死循环），且 `raw[:idx]` 恰好在跨界密钥完整结束处闭合，`remaining` 保留的是 100% 原始未改写后缀字节。

### 3.2 `StreamingEngine` 与 `ctx` 零签名破坏透传（`internal/sandbox/runtime` + `internal/tool/runtime`）

1. 在 `internal/sandbox/runtime/spec.go` 中定义：
   ```go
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

   func WithExecOutputStreams(ctx context.Context, stdout, stderr io.Writer) context.Context
   func ExecOutputStreamsFromContext(ctx context.Context) (stdout, stderr io.Writer)
   ```
2. `PodmanEngine.ExecStream`、`HostEngine.ExecStream` 与 `DispatchEngine.ExecStream` 使用 `io.MultiWriter(NewCappedBuffer(DefaultMaxCapturedStdioBytes+1), safeStreamWriter{w: stream})` 同时满足有界终态捕获与实时流分发（`safeStreamWriter.Write` 吞掉下游错误恒返 `len(p), nil`）；既有 `Exec` 一行委托 `ExecStream(..., nil, nil)`。
3. `toolruntime.NewPodmanContainerExec(engine, containerName)`（`internal/tool/runtime/executor.go:40`）保持**原函数签名不变**，仅在闭包内增加：
   ```go
   stdoutW, stderrW := sandboxruntime.ExecOutputStreamsFromContext(ctx)
   if (stdoutW != nil || stderrW != nil) {
       if se, ok := engine.(sandboxruntime.StreamingEngine); ok {
           res, err := se.ExecStream(ctx, containerName, workDir, command, env, stdinReader, stdoutW, stderrW)
           return res.Stdout, res.Stderr, res.ExitCode, err
       }
   }
   ```
   由此 `WorkerRunner.toolExecForContainer`、`withHostDeviceEnv`（GPU 隔离）、`ToolExecFactory`、`cli/server_cmd.go` 与 `cli/worker_cmd.go` **一行不改即全链路生效**！

### 3.3 `redactingLineStreamer` 批内合并、双上限熔断与尾 `\n` 契约（`internal/tool/runtime/stream.go`）

```go
const (
    MaxStreamLineBytes     = 16 << 10 // 单次发射上限 16 KiB
    MaxStreamTotalBytes    = 2 << 20  // 单次工具调用累计发射字节上限 2 MiB
    MaxStreamEvents        = 2048     // 单次工具调用累计发射事件数上限（防 yes "" 放大）
    maxSecretHoldbackBytes = 8192     // MaxStreamLineBytes / 2，覆盖编码膨胀后的 2-4 KiB JWT/PEM
    streamTruncatedNotice  = "[tool stdio stream truncated]\n"
)
```

1. **共享 `streamBudget`（互斥锁保护 `stdout`/`stderr` 双实例）**：
   - `Emit(text string)`：空串直接忽略；检查 `emittedEvents >= MaxStreamEvents || emittedBytes+int64(len(text)) > MaxStreamTotalBytes`——若超限且 `!noticeSent`，置 `noticeSent = true`、`exhausted = true` 并在锁外发射唯一一次 `streamTruncatedNotice`（自带尾 `"\n"`）；未超限时递增 `emittedEvents++`、`emittedBytes += int64(len(text))` 并在锁外调用 `obs(...)`；
   - `Exhausted() bool`：超限后 `Write(p)` 立即清空内部 `buf` 并 `O(1)` 返回 `len(p), nil`。
2. **批内多行合并与 `\n` 规则**：
   - 每次 `Write(p)` 内，用 `var batch strings.Builder` 收集本次切出的全部完整行：
     - 遇 `\n` 或后跟非 `\n` 的 `\r` 切出 `rawLine`（消费 `\r\n` 组合不生空行），经 `redactor.Scrub(sanitizeValidUTF8(rawLine))` 脱敏后**追加 `"\n"`**；
     - 若 `batch.Len() > 0 && batch.Len()+len(lineWithLF) > MaxStreamLineBytes`，先 `budget.Emit(batch.String())` 并 `batch.Reset()`，再写入 `batch`；
     - 若无行分隔符且 `len(buf) >= MaxStreamLineBytes + holdback`：先刷出已累积的 `batch`，再调用 `emitted, rem := redactor.ScrubStreamChunk(buf, maxSecretHoldbackBytes)`，`buf = rem`，对 `emitted` 直接调用 `budget.Emit(emitted)`（**不加 `"\n"`**，因该行尚未结束，前端 `logStream.ts` 会保持 `open` 并在后续块到达时自动拼接！）；
   - `Write(p)` 退出前若 `batch.Len() > 0`，一次性 `budget.Emit(batch.String())`；
   - 子进程退出后调用 `Flush()`：若剩余 `buf` 非空且未超预算，执行 `redactor.Scrub(sanitizeValidUTF8(buf)) + "\n"` 发射一次。

### 3.4 `RunQCPhase` 事件补全与 `GateController.EmitToolOutput`（`internal/session`）

1. **`internal/session/runner.go:315-355`（`RunQCPhase`）**：
   参照 `RunWorkPhase`（`runner.go:183-207, 248-251`），在 `RunQCPhase` 构造 `GateController` 前建立 `eventMu` + `eventSink` + `forwardEvent`，将 `OnEvent: forwardEvent` 传入 `NewGateController(GateControllerConfig{Hooks: cfg.Hooks, Quota: quota, Now: cfg.Now, OnEvent: forwardEvent})`（若 `QCSessionConfig` 无 `Now` 可按需补充 `Now func() time.Time` 便于单测），并在第 354 行得到 `emit := stampSessionEvent(...)` 后立即将 `eventSink = emit`！
2. **`internal/session/gates.go`**：
   ```go
   func (g *GateController) EmitToolOutput(callID, toolName, text string) {
       if g == nil || text == "" {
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
3. **`internal/session/runner.go:772` & `internal/session/protocol_tools.go:237`**：
   两处均用 `obsCtx := toolruntime.WithToolOutputObserver(ctx, call.CallID, func(chunk toolruntime.ToolOutputChunk) { gates.EmitToolOutput(chunk.CallID, chunk.ToolName, chunk.Text) })` 包装 `ctx` 后调用 `exec`。

---

## 4. 必测用例矩阵与验收命令

### 4.1 Tier 1 必测功能与安全对抗用例

1. **`internal/redact` 流式防切碎与边界测试（`redactor_test.go`）**：
   - 连续 40 个 `512` 字节密钥（或 `2048` 字节 JWT 经 Base64 膨胀）填满无换行行触发 `ScrubStreamChunk` → 零 Panic、零明文泄漏、`remaining` 不含 `"[redacted]"`；
   - 构造 `24 KiB` 连续 `0x80` 非 UTF-8 字节流触发 `ScrubStreamChunk` → 单次推进 `cut >= 16384`，零死循环；
   - 合法 3 字节中文 UTF-8 字符恰好跨在 `cut` 上 → 精确回退到字符起始字节不产生 `` 乱码；
   - 跨界慢路径断言：将多个长/短重叠密钥故意排布在 `cut` 两侧，断言分段 `ScrubStreamChunk` 拼接 + 尾段 `Scrub` 的结果与对整串直接调用 `r.Scrub` **100% 逐字节一致**。
2. **`redactingLineStreamer` 防洪泛与前端 `DELTA_KINDS` 契约测试（`stream_test.go`）**：
   - `yes ""`（连续写入 `50,000` 个 `"\n"`）→ 在批内合并与 `MaxStreamEvents = 2048` / `MaxStreamTotalBytes = 2 MiB` 双重约束下精确截停，仅收到 1 条 `[tool stdio stream truncated]\n`，绝不触发海量事件；
   - 节点级 `Redactor` 中的 `sensitive` HCL 变量 + 工具 `EnvRefs` 密钥均在跨 `Write` 与跨 `16 KiB` 切块边界时 100% 脱敏；
   - 多行输出断言：完整行事件末尾带 `"\n"`，超 `16 KiB` 强制切块首段不带 `"\n"`、尾段带 `"\n"`（可直接复刻 `logStream.ts` 的 `split('\n')` 规则验证行切分无粘连）。
3. **Work & QC 双阶段会话观测与 `LastActivity()` 推进测试（`internal/session/tool_stream_test.go`）**：
   - 分别驱动 `RunWorkPhase` 与 **`RunQCPhase`** 执行边输出进度边写 `SOFA_TOOL_RESULT_PATH` 的自定义工具，断言两个阶段均实时收到带精确 `ToolCallID`、`ToolName`、`SessionRole`（`"worker"` / `"qc"`）、`Round`、`SessionID`、`Model` 与尾 `"\n"` 的 `EventToolShellOutput`；
   - 注入可控时钟 `GateControllerConfig.Now`，在工具输出第 1 批与第 2 批日志之间推进模拟时钟，断言 `gates.LastActivity()` 随每次 `EmitToolOutput` 同步前移；
   - 回归验证宿主机 `withHostDeviceEnv` 包装在流式 `ctx` 透传下仍精确注入租约 `CUDA_VISIBLE_DEVICES`。

### 4.2 必测验收命令清单

```powershell
# 1. 格式与静态检查
gofmt -s -w .
go vet ./...

# 2. 流式脱敏、会话双阶段观测与全仓 Tier 1 回归测试
go test ./internal/redact/... ./internal/sandbox/runtime/... ./internal/tool/runtime/... ./internal/session/... ./internal/worker/runner/... ./internal/worker/daemon/... -count=1 -v
go test ./... -count=1

# 3. Tier 2 真实容器流式输出端到端联调
go test -tags=integration ./internal/tool/runtime/... ./internal/worker/runner/... -run "Test.*(ToolStream|OutOfBand)" -count=1 -v
```
