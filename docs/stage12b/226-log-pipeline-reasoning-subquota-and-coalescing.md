# 分片 226：日志管道 `4 MiB` 推理增量独立子配额与 `4 KiB` 分块聚合防截断加固

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md)、[anti-amnesia-and-read-loop-design.md](./anti-amnesia-and-read-loop-design.md)（第 4.4 节）及既有契约 `specs/fix-issue22-log-cap-runtime-usage/spec.md`。
> **前置依赖**：`219`。
> **工作量预算**：`C=2, B=2, L=2 (≈750 LOC daemon logPipeline + executor events), S=2, G=0 => SWU=8`（上限 `<=12`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  在不破坏 Issue #22 既有 `DefaultMaxLogBufferBytes (16 MiB)` + `DefaultLogMetadataBytes (1 MiB)` 总上限契约与 `summarizeSessionRuntime` 解析兼容性的前提下，为高推理强度（`reasoning_effort = "high"`）会话提供日志防截断保护，同时覆盖旧 Daemon 管道与 Stage 13 `SofaWorkerExecutor` 新事件转发管道：
  1. 新建通用纯 Go 聚合与限流器 `nib/session/reasoning_log_budget.go`（零内部依赖，供两套 Worker 管道直接复用）：
     - **分块聚合（Coalescing）**：对连续到达且 `(SessionRole, Round, SessionID, MessageID)` 相同的 `EventAssistantReasoningDelta` 按 **`4 KiB` 文本阈值**（或在遇到任何非 `EventAssistantReasoningDelta` 事件、Flush/Close 时立即冲刷）合并为单条 `EventAssistantReasoningDelta`，将单轮 40,000 条逐 Token 帧压缩至 ~1,000 条以内，大幅降低 JSONL 行开销与 PubSub RPC 压力；
     - **独立推理子配额（`DefaultMaxReasoningLogBytes = 4 * 1024 * 1024`）**：累计写入的 `assistant_reasoning_delta` 字节数达到 `4 MiB`（或 `min(4 MiB, MaxLogBufferBytes / 4)`）后，输出且仅输出 **1 条** 显式可观测的 `session_warning` / 标记（`"reasoning_log_truncated: assistant_reasoning_delta exceeded 4 MiB sub-quota; tool calls, outputs, and messages continue normally"`），随后仅丢弃超出部分的 `assistant_reasoning_delta`，**为 `tool_execution_start`、`tool_shell_output`、`tool_execution_complete` 与 `assistant_message` 硬保底留出不少于 `12 MiB` 的主日志空间**！
  2. 将该聚合限流器接入 `internal/legacy/worker/daemon/daemon.go`（`nodeLogPipeline`）与 `internal/worker/runner/sofa_worker_executor.go`（`forwardHarnessEvents`）。
- **严禁触碰的禁区**：
  - **严禁破坏 Issue #22 契约**：`DefaultMaxLogBufferBytes (16 MiB)`、`DefaultLogMetadataBytes (1 MiB)`、`log_truncated` 主池溢出标记格式、周期性增量上传与 `summarizeSessionRuntime` 行为必须 100% 保持原测试全绿；
  - **严禁丢弃或延迟冲刷非推理事件**：一旦有 `tool_execution_start`、`assistant_message_delta`、`assistant_usage` 等任何其他事件进入管道，必须**先同步冲刷缓冲中的推理尾块**再发射该事件，保证事件时序 100% 严格保序！

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Create | `nib/session/reasoning_log_budget.go` | `ReasoningLogGate`：同归属 `4 KiB` 聚合缓冲、非推理事件前置保序冲刷、`4 MiB` 推理子配额与单次截断告警 |
| Create | `nib/session/reasoning_log_budget_test.go` | 验证 40,000 帧 > 20 MiB 推理增量下聚合压缩、`4 MiB` 精准熔断、保序冲刷与后续工具日志 100% 保留 |
| Modify | `internal/legacy/worker/daemon/daemon.go` | `nodeLogPipeline.Emit` / `uploadIfDirtyLocked` / `FlushAndClose` 接入 `ReasoningLogGate`（每处修改 `<= 15` 行） |
| Modify | `internal/legacy/worker/daemon/daemon_log_cap_test.go` | 新增 `20 MiB` 推理流 + 工具调用集成测试，同时确保原有 Issue #22 全部测试保持 100% 通过 |
| Modify | `internal/worker/runner/sofa_worker_executor.go` | `forwardHarnessEvents`（及结束收尾处）接入 `ReasoningLogGate` |
| Modify | `internal/worker/runner/sofa_executors_test.go` | 验证 `SofaWorkerExecutor` 事件流同样享受 `4 KiB` 推理聚合与 `4 MiB` 子配额保护 |

---

## 3. 保姆级实现步骤与精确代码骨架

### 步骤 3.1：实现 `nib/session/reasoning_log_budget.go`（每函数 `<= 45` 行）

```go
const (
	DefaultReasoningCoalesceBytes = 4 * 1024
	DefaultMaxReasoningLogBytes   = 4 * 1024 * 1024
	ReasoningTruncatedPrefix      = "reasoning_log_truncated:"
)

type ReasoningLogGateConfig struct {
	CoalesceBytes int   // <= 0 defaults to 4 KiB
	MaxBytes      int64 // <= 0 defaults to 4 MiB; if PrimaryMaxBytes > 0 && MaxBytes > PrimaryMaxBytes/4, clamp to PrimaryMaxBytes/4
	PrimaryMax    int64 // Optional: total primary spool cap (e.g. 16 MiB) for proportional scaling in small-cap unit tests
}
```

**关键行为细节（务必注意小容量单测缩放！）**：
- 若单测将 `MaxLogBufferBytes` 设为小数值（如 `64 KiB` 测试主池 `log_truncated`），如果 `ReasoningLogGate` 死板取 `4 MiB`，小容量单测看不出比例关系；反之若设置了 `PrimaryMax > 0`，默认推理子配额取 `min(DefaultMaxReasoningLogBytes, PrimaryMax / 4)`（且若调用方显式指定了 `ReasoningMaxBytes` 则以显式值为准）！这样在生产 `16 MiB` 下精确等于 `4 MiB`（保底留 `12 MiB` 给工具与正文），在小容量单测中也能按 `1/4` 比例精准验证！
- `Process(ev runtime.Event, emit func(runtime.Event))`（内部自带 `sync.Mutex`）：
  1. 若 `ev.Kind != runtime.EventAssistantReasoningDelta`：
     - 先调 `g.flushPendingLocked(emit)` 把尚未发出的聚合推理块发出去（**严格保序**）；
     - 直接调 `emit(ev)`（注意：`EventContextPressure` 也可正常流经或按既有 `eventKindLabel` 序列化）；
     - 返回。
  2. 若 `ev.Kind == runtime.EventAssistantReasoningDelta`：
     - 若 `ev.Text == ""` 直接忽略；
     - 若 `g.exhausted`（已达推理子配额）：`g.suppressedCount++`，直接丢弃返回；
     - 若当前有缓冲块但归属键 `(SessionRole, Round, SessionID, MessageID)` 与 `ev` 不同：先 `g.flushPendingLocked(emit)`；
     - 检查配额：若 `g.emittedReasoningBytes + int64(g.buf.Len()) + int64(len(ev.Text)) > g.effectiveMaxBytes`：
       - 计算还能塞进配额的剩余 UTF-8 安全前缀字节并刷出最后一块；
       - 置 `g.exhausted = true`、`g.suppressedCount++`；
       - 发射 **1 条** 同会话归属的 `runtime.Event{Kind: runtime.EventSessionWarning, TimestampUnixNano: ev.TimestampUnixNano, SessionRole: ev.SessionRole, Round: ev.Round, SessionID: ev.SessionID, Model: ev.Model, Text: fmt.Sprintf("reasoning_log_truncated: assistant_reasoning_delta reached %d bytes sub-quota; further raw reasoning deltas suppressed to preserve >=75%% log capacity for tool calls and outputs", g.effectiveMaxBytes)}`；
       - 返回。
     - 否则将 `ev.Text` 写入 `g.buf`；若 `g.buf.Len() >= g.coalesceBytes`，立即 `g.flushPendingLocked(emit)`。
- `Flush(emit func(runtime.Event))`：在周期性定时上传（`startPeriodicFlush`）与任务收尾（`FlushAndClose` / 执行结束）时调用，确保最后不足 `4 KiB` 的推理尾块绝不滞留内存！

### 步骤 3.2：对接 `nodeLogPipeline` 与 `forwardHarnessEvents`

1. 在 `internal/legacy/worker/daemon/daemon.go`：
   - `nodeLogPipeline` 增加字段 `reasoningGate *session.ReasoningLogGate`（在 `newNodeLogPipeline` 中以 `PrimaryMax: cfg.MaxBytes` 初始化）；
   - 将原 `Emit(ev)` 拆为两层：外层 `Emit(ev)` 仅调 `p.reasoningGate.Process(ev, p.emitRaw)`，原 `Emit` 逻辑原封不动改名为 `emitRaw(ev)`；
   - 在周期性 tick 上传前与 `FlushAndClose` 开头先调 `p.reasoningGate.Flush(p.emitRaw)`；
   - 顺手在 `eventKindLabel` 中补上 `EventContextPressure -> "context_pressure"` 与 `EventCompactionCompleted -> "compaction_completed"`（并在 `logEventIsStructural` 中把 `EventCompactionCompleted` 标为 `true` 结构化事件，使其即使在极端主池满载后也能记入 `1 MiB` 元数据区！）。
2. 在 `internal/worker/runner/sofa_worker_executor.go`：
   - `forwardHarnessEvents`（同时返回 `emitFn` 与 `flushFn`，或在 `defer` 收尾处调 `gate.Flush`）接入同一个 `session.NewReasoningLogGate`，并在 `harnessEventKindName` 中同步补上 `"context_pressure"` 与 `"compaction_completed"`。

---

## 4. 必过单测清单与精确验收命令

1. `TestReasoningLogGate_40kDeltas20MiBPreserves100PercentToolLogs`（对应总纲必过矩阵第 6 项）：
   - 灌入 `40,000` 条各 `550` 字节的 `EventAssistantReasoningDelta`（总计 `> 21 MiB`），中间穿插和末尾跟随 `100` 条 `EventToolExecutionStart`、`EventToolShellOutput`、`EventToolExecutionComplete` 与 `EventAssistantMessage`；
   - 断言：① 实际产出的 `assistant_reasoning_delta` 事件条数因 `4 KiB` 聚合降至 `<= 1,100` 条且累计文本严格 `<= 4 MiB`；② 恰好出现 `1` 条 `reasoning_log_truncated:` 告警；③ **全部 100 条工具调用/输出/正文事件在 `16 MiB` `nodeLogPipeline` 中 100% 完整落盘，主池 `log_truncated` 发生次数为 `0`**！
2. `TestReasoningLogGate_StrictOrderingBeforeToolStart`：
   - 先发 `500` 字节推理 delta（不足 `4 KiB`），紧接着发 `EventToolExecutionStart`；
   - 断言推理块在 `EventToolExecutionStart` **之前**被立即冲刷，顺序丝毫不乱。
3. 运行 `go test ./internal/legacy/worker/daemon/... -run TestNodeLogPipeline -count=1` 确保 Issue #22 既有全部日志上限测试零回归！

### 本片验收门禁命令

```bash
go test ./nib/session/... ./internal/legacy/worker/daemon/... ./internal/worker/runner/... -count=1
go run ./scripts/check-go-quality.go
```
