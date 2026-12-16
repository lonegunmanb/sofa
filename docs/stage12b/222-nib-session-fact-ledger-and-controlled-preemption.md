# 分片 222：`ExecutionFactLedger` 物理事实账本、`16 KiB` 换脑交接预算与 `RetryExecutor` 受控抢占通道

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [anti-amnesia-and-read-loop-design.md](./anti-amnesia-and-read-loop-design.md)（尤其第 3.1–3.2 节与铁律 4）。
> **前置依赖**：`221`。
> **工作量预算**：`C=3, B=1, L=2 (≈1.1k LOC watchdog+recent_diary), S=2, G=0 => SWU=8`（上限 `<=12`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  为分片 `223` 的主动换脑与被动压缩回注备齐三块独立且经单测验证的底座：
  1. 新建 `nib/session/fact_ledger.go`：实现零业务假设、带 `6 KiB` 硬上限的物理事实账本 `ExecutionFactLedger`（记录当前工作区变更文件列表、最近 3 次写操作/测试构建命令及真实退出码、当前快照已读路径/行段或只读命令摘要；**文件一旦被修改立即标记 `[MODIFIED SINCE READ]` 失效**，防止压缩后按旧行号盲改）；
  2. 扩展 `nib/session/recent_diary.go`：新增 `DefaultHandoffDiaryMaxBytes = 16 * 1024`（`16 KiB`）与 `FormatHandoffDiarySummary(diaries []CheckpointDiary) string`，确保 80% 水位主动换脑时的多文件 `file:line:func` 交接单不被普通续跑的 `4 KiB` 上限截断；
  3. 扩展 `nib/session/watchdog.go`：在 `WatchdogTurnOptions` 与 `RetryExecutor` 中新增**非错误受控抢占通道（`PreemptCh <-chan TurnPreemptReason`）**，复用 `stallWatchdog` 同款 `abortMu` + `sess.Abort` + `2s abortGrace` + `cancelTurn()` + `WaitForZeroActiveTools(ctx)` 双栅栏，**屏蔽中断产生的 `turnErr`、绝不触发 `retryTurnFailure` 原地重试旧会话、绝不消耗 `ModelCallRetries` 或 `stallRecoveries`**。
- **严禁触碰的禁区**：
  - 严禁在 `nib/session/fact_ledger.go` 中引入 `os/exec` 或单独的 `"git"` 字面量（铁律 2）；
  - 严禁破坏 `StallWatchdog` 原有的超时重连（`recoverStalledTurn`）与瞬态重试（`retryTurnFailure`）单测行为；
  - 本片暂不改 `runner.go` 的主循环换脑编排（留待 `223`）。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Create | `nib/session/fact_ledger.go` | `ExecutionFactLedger`（`<= 6 KiB` LRU、最近 3 条写/验证记录、已读列表修改失效、Markdown 渲染） |
| Create | `nib/session/fact_ledger_test.go` | 验证已读提取、文件修改后 `[MODIFIED SINCE READ]` 失效、最近 3 条命令退出码与 `6 KiB` UTF-8 安全裁剪 |
| Modify | `nib/session/recent_diary.go` | 新增 `DefaultHandoffDiaryMaxBytes = 16384` 与 `FormatHandoffDiarySummary` |
| Modify | `nib/session/recent_diary_test.go` | 验证 `12 KiB` 高密度代码坐标交接单在 `FormatHandoffDiarySummary` 下零截断保留 |
| Modify | `nib/session/watchdog.go` | 新增 `TurnPreemptReason`、`WatchdogTurnOptions.PreemptCh` 与 `RunTurnWithPreemption` 受控抢占退出路径 |
| Create | `nib/session/preempt_turn_test.go` | 验证受控抢占触发 `Abort`、等待在途 Host Tool 排空、屏蔽 `499 turn cancelled` 错误且 0 次原地重试 |

*(注：直接在 `nib/session/watchdog.go` 新增方法 `RunTurnWithPreemption(ctx, sess, prompt, opts) (runtime.TurnSummary, TurnPreemptReason, error)`，原 `RunTurnWithRetryAndWatchdog` 直接委托调用它并忽略 `TurnPreemptReason`，实现 100% 零调用点破坏！)*

---

## 3. 保姆级实现步骤与精确代码骨架

### 步骤 3.1：实现 `nib/session/fact_ledger.go`（每函数 `<= 55` 行）

1. 数据结构与容量上限：
   ```go
   const (
   	DefaultFactLedgerMaxBytes      = 6 * 1024
   	maxFactLedgerRecentActions     = 3
   	maxFactLedgerTrackedReadItems  = 24
   )

   type FactActionRecord struct {
   	Summary     string // e.g. "WRITE Edit internal/server/handler.go" or "EXEC go test ./..."
   	HasExitCode bool
   	ExitCode    int32
   	Succeeded   bool
   }

   type FactReadEntry struct {
   	Target       string // File path (if extracted) or normalized command signature
   	RangeOrQuery string // e.g. "lines 100-260" or "sed -n '100,260p' a.go"
   	Modified     bool   // Flipped to true as soon as Target appears in ChangedFiles or a WRITE targets it
   }
   ```
2. 核心更新接口（线程安全或由 `GateController.mu` 保护）：
   - `RecordRead(toolName string, argsJSON []byte, commandPreview string)`：
     - 优先从结构化 JSON 参数提取常见路径键（`"path"`, `"file_path"`, `"filePath"`, `"TargetFile"`）与行段键（`"offset"`/`"limit"`, `"start_line"`/`"end_line"`, `"StartLine"`/`"EndLine"`）；
     - 若为 `EXEC` 命令，用轻量辅助函数 `extractShellReadTarget(commandPreview)` 提取 `sed -n '<range>' <file>`、`head`/`tail`/`cat`/`nl` 末尾文件路径或 `go doc <sym>`；提取不出路径时以截断至 120 字符的规范化命令作为 `Target`；
     - 同 `(Target, RangeOrQuery)` 去重并移至 LRU 队尾，超出 `24` 条淘汰最老项；若之前 `Modified == true` 的文件被**重新读取**，重置 `Modified = false`！
   - `RecordAction(cat runtime.ToolCategory, toolName string, argsJSON []byte, commandPreview string, succeeded bool, hasExit bool, exitCode int32)`：
     - 仅记录 `cat == ToolCategoryWrite` 或 `ClassifyShellCommand(commandPreview) == ShellCommandVerifier`（保留最近 3 条环形缓冲）；
     - 若为 `WRITE` 且从 `argsJSON` 提取出目标文件路径，立即将 `reads` 中同路径（或后缀匹配同一相对路径）条目的 `Modified` 置为 `true`。
   - `ObserveSnapshot(prevChanged []string, snap WorkspaceSnapshot)`：
     - 更新最新 `changedFiles = slices.Clone(snap.ChangedFiles)`；
     - 若 `snap.Digest != l.lastDigest && l.lastDigest != ""`：遍历本次新增或发生变更的路径，将匹配到的 `FactReadEntry.Modified` 置为 `true`；若无法精确区分具体哪个文件变了（例如 `ChangedFiles` 列表相同但某文件二次编辑改了大小），则将 `ChangedFiles` 中所有路径对应的 `FactReadEntry.Modified` 置为 `true`！
   - `FormatSnapshot() string`：
     - 输出紧凑客观的 `## Physical Execution Fact Snapshot` Markdown 块，包含：
       1. `Workspace Dirty/Artifact Files`: 当前 `changedFiles`（空则写 `clean (no uncommitted changes)`）；
       2. `Recent Write & Verification Actions (latest 3)`: 含退出码（如 `exit=0` / `exit=1` / `failed`）；
       3. `Files Read At Current Snapshot (no need to re-read unchanged entries)`: 仅列出 `Modified == false` 的条目；对 `Modified == true` 的条目单独列一行提示 `[MODIFIED SINCE LAST READ — re-read target lines before patching]: <paths>`；
     - 最终通过 `truncateUTF8(out, DefaultFactLedgerMaxBytes)` 保证绝对不超过 `6 KiB` 且合法 UTF-8。

### 步骤 3.2：扩展 `nib/session/recent_diary.go`

新增 8 行导出函数：
```go
const DefaultHandoffDiaryMaxBytes = 16 * 1024

// FormatHandoffDiarySummary formats the latest two checkpoint diaries within an expanded 16 KiB
// budget for controlled 80%-watermark session handoffs so exact file:line:symbol coordinates survive.
func FormatHandoffDiarySummary(diaries []CheckpointDiary) string {
	return FormatRecentDiarySummaryWithLimit(diaries, DefaultRecentDiaryMaxEntries, DefaultHandoffDiaryMaxBytes)
}
```

### 步骤 3.3：在 `nib/session/watchdog.go` 实现受控抢占 `RunTurnWithPreemption`（铁律 4）

1. 定义抢占原因类型：
   ```go
   type TurnPreemptReason int

   const (
   	TurnPreemptNone TurnPreemptReason = iota
   	TurnPreemptContextHandoff
   	TurnPreemptBlindGateDeny
   )
   ```
2. 在 `WatchdogTurnOptions` 中新增：`PreemptCh <-chan TurnPreemptReason`（`nil` 表示不启用受控抢占）。
3. 在 `runSingleTurnWithWatchdog`（拆出 35 行辅助监听函数 `watchTurnPreemption` 以确保 `funlen <= 80`）中：
   - 当从 `opts.PreemptCh` 收到非零 `reason` 时，与 `stallWatchdog.triggerStall` 共享同一个 `abortMu`：
     1. 若 `!turnFinished.Load()`，原子记录 `preemptReason.Store(int32(reason))`（**注意：绝不要置 `stalled.Store(true)`**！）；
     2. 在 `min(maxAbortTimeout, abortGrace)` 超时内调用 `sess.Abort(abortCtx)`；
     3. 锁外等待 `turnFinishedCh` 或 `abortGrace (2s)` 到期；
     4. 若仍未结束，在 `abortMu` 下调用 `cancelTurn()` 强制断开单轮流。
4. 在 `runTurnRetryLoop` 中接收 `(summary, stalled, preemptReason, turnErr)`：
   - 保持 `opts.Gates.AbortTurnCleanup(stalled || preemptReason != TurnPreemptNone || turnErr != nil)` 清理在途非宿主工具预留；
   - **核心分支（放在 `if ctx.Err() != nil` 之后、`if stalled` 之前）**：
     ```go
     if preemptReason != TurnPreemptNone {
         if opts.Gates != nil {
             if waitErr := opts.Gates.WaitForZeroActiveTools(ctx); waitErr != nil {
                 return runtime.TurnSummary{}, TurnPreemptNone, waitErr
             }
         }
         // 受控抢占不是故障：吞掉因 Abort/cancelTurn 产生的 turnErr，0 重试直接返回顶层！
         return summary, preemptReason, nil
     }
     ```

---

## 4. 必过单测清单与精确验收命令

1. `TestExecutionFactLedger_InvalidatesModifiedFileAndCapsAt6KiB`：
   - 先记录读取 `server.go` (`100-250`) 与 `config.go` (`1-80`)；
   - 模拟对 `server.go` 执行一次 `Edit`（或 `ObserveSnapshot` 报告 `server.go` 变更）；
   - 断言 `FormatSnapshot()` 中 `config.go` 仍在“无需重读”清单，而 `server.go` 被移入 `[MODIFIED SINCE LAST READ]`！再灌入 200 条超长记录断言输出字节数 `<= 6144` 且 `utf8.ValidString` 为真。
2. `TestFormatHandoffDiarySummary_Preserves12KiBCoordinates`：构造一条含 12 KiB 精确文件行号与签名的 `CheckpointDiary`，验证 `FormatRecentDiarySummary` 截断至 `4 KiB`，而 `FormatHandoffDiarySummary` 100% 完整保留无 `[truncated]`。
3. `TestRunTurnWithPreemption_DrainsInFlightHostToolAndSkipsRetry`：
   - 构造一个模拟插件：在 `InvokeHostTool("sofa_checkpoint")` 返回后异步收到 `AbortTurn`，随后 `RunTurn` 返回 `HarnessError{Category: ErrorCategoryTransient, HTTPStatusCode: 499, Message: "turn cancelled"}`；
   - 设置 `RetryPolicy{ModelCallRetries: 3, LifecycleRetries: 3}`；
   - 断言 `RunTurnWithPreemption` 返回 `err == nil`、`reason == TurnPreemptContextHandoff`、`RunTurn` 总调用次数严格等于 **`1`**（绝不触发第 2 次重试！），且在途 Host Tool 100% 执行完毕后才返回。

### 本片验收门禁命令

```bash
go test ./nib/session/... -count=1
go run ./cmd/hookspurity ./nib/...
go run ./scripts/check-go-quality.go
```
