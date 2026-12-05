# Issue #17c 保姆级修复规格书：Worker 实时日志非阻塞发布、秒级增量归档与工具执行摘要

## 1. 背景与根因诊断

在长时间运行的 Agent 编码会话中，即使前端 WebSocket 正常连接，用户在页面上仍常感到“Agent Session 更新慢、像卡住了一样”，排查 `internal/worker/daemon/daemon.go` 定位到后端算力面日志管道（`nodeLogPipeline`）的 3 个根因：

1. **`.jsonl` 日志仅在 `sofa_checkpoint` 与节点结束时才上传 `BlobStore`**（`daemon.go` 第 `1621`–`1623`、`1634` 行）：
   - 节点运行期间若长达数分钟尚未触发第一次 `sofa_checkpoint`（或距上次 Checkpoint 已过去数分钟），此时用户新打开页面、刷新浏览器、展开卡片或点击 `Refresh`，`GET /api/v1/runs/{run_id}/nodes/{node_id}/logs` 从 `BlobStore` 只能拿到 `404` 空结果或数分钟前的旧快照，中间窗口期的全部进展在页面上完全空白。
2. **工具调用事件（`tool_execution_start` / `tool_execution_complete` / `subagent_*`）正文为空字符串**：
   - 当 Agent 连续执行文件查看、编辑（`view`、`edit_file`、`grep`）或刚启动耗时编译测试命令（如 `bash: go test ./...` 前十几秒尚未产生新 `stdout`）时，`harnessruntime.Event` 携带了 `ToolName`、`ArgumentsJSON` 或 `SubagentName`，但 `ev.Text` 为 `""`。`daemon.go` 第 `1590` 行直接赋空文本，导致前端在十几次工具交互期间只能看到空正文或无进展静默，体感像会话挂死。
3. **`Emit()` 在 `RunTurn` 事件流热路径上同步阻塞等待 Dapr `PublishEvent`**（`daemon.go` 第 `1599`–`1603` 行）：
   - LLM 高速流式输出 `assistant_reasoning_delta` / `assistant_message_delta` 时每秒产生数十至上百个分片，每个分片都在回调线程同步等待一次 Dapr PubSub RPC（上限 `2s`），造成流式输出卡顿反压。

---

## 2. 涉及修改文件清单与严禁越界红线

### 2.1 允许修改的文件清单（纯后端 `internal/worker/daemon` 切片，零前端文件冲突）

| 层级 | 文件路径 | 操作类型 | 核心职责 |
| :--- | :--- | :--- | :--- |
| Worker 守护进程 | `internal/worker/daemon/daemon.go` | 修改 | `Options.LogFlushInterval`、定期脏快照上传（带 `uploadMu` 防乱序覆盖）、有序非阻塞 PubSub 发送队列（带检查点/关闭排空屏障）、脱敏工具参数单行摘要 |
| Worker 单测 | `internal/worker/daemon/daemon_live_log_test.go` | 新增 | 验证运行期定时增量快照可读、非阻塞有序 PubSub 与检查点同步屏障、工具参数摘要生成及 `068` 敏感词脱敏闭环 |

### 2.2 必须死守的防翻车红线

1. **严禁修改 `web/`、`internal/webui/`、`internal/actor/`、`internal/server/` 下任何文件**：本切片严格限定在 `internal/worker/daemon/` 包内，确保与前端切片 `issue-17b` 及控制面 Actor 切片 100% 并行无冲突。
2. **严守 `TestNodeLogPipeline_CarriesSessionMetadata` 字节级一致性契约**（`daemon_log_metadata_test.go` 第 `160`–`165` 行）：
   - 每一条写入 `.jsonl` 归档文件的 `LogEvent` 与发布到 `sofa-events` PubSub 主题的 `LogEvent` **必须共享完全相同的结构体与序列化结果（字节级一致）**！严禁对归档流和 PubSub 流构造不同字段（且严禁在常规容量内合并改写带 `EventID` 的事件内容）。
3. **严守检查点与关闭时的确定性同步屏障**（`daemon_test.go` 第 `310`、`399` 行）：
   - 当 `Emit` 遇到 `ev.Kind == harnessruntime.EventToolExecutionComplete && ev.ToolName == "sofa_checkpoint"` 时，以及在 `FlushAndClose()` 返回前，**必须同步排空（drain）当前已入队的全部 PubSub 事件**，保证紧随 `sofa_checkpoint` 或任务完成断言 `pubsub.Records()` 的既有单测 100% 无竞态通过。
4. **严守 `daemon_test.go` 第 `3758` 行零凭据 `Put` 次数与 Fail-Closed 契约**：
   - `Options.LogFlushInterval` 默认设为 `3 * time.Second`（瞬间完成的既有单测不会触发后台定时 `Put`，保证短任务仍只执行 `1` 次最终 `Put`）；
   - 后台定时快照上传仅做 Best-Effort 增量刷新（不因瞬时网络抖动污染 `p.uploadErr`，且当 `!blobStoreIsWritable(p.cfg.BlobStore)` 时直接跳过后台定时快照），而 `sofa_checkpoint` 触发的上传与 `FlushAndClose()` 的最终全量上传**必须继续严格执行 `blobStoreIsWritable` 检查与 `recordUploadErr` Fail-Closed 契约**！
5. **严守 `068` 秘密脱敏红线**：从 `ev.ArgumentsJSON` 或 `ev.SubagentName` 合成的任何可读摘要字符串，**必须先经过 `p.cfg.Redactor.Scrub(...)` 脱敏**后才能写入 `LogEvent.Text`，绝不能把工具参数中的 Token、密码或敏感变量泄漏到实时流或 `.jsonl` 中。

---

## 3. 分步保姆级修改指南

### Step 1：为 `daemon.Options` 与 `logPipelineConfig` 增加可配置的增量刷盘间隔

1. 在 `internal/worker/daemon/daemon.go` 顶部常量区新增：
   ```go
   const (
   	DefaultLogFlushInterval = 3 * time.Second
   	maxLogPubSubQueue       = 4096
   	maxToolSummaryRunes     = 200
   )
   ```
2. 在 `Options` 结构体（第 `366` 行 `MaxLogBufferBytes` 附近）新增字段：
   ```go
   // LogFlushInterval controls how often dirty bytes in an active node/merge JSONL log are
   // snapshotted to BlobStore while the task is still running. <= 0 defaults to 3s.
   LogFlushInterval time.Duration
   ```
   并在构造 `logPipelineConfig` 时传入 `FlushInterval: d.logFlushInterval()`（`<= 0` 时取 `DefaultLogFlushInterval`）。

---

### Step 2：合成工具调用与子代理可读摘要（字节级同源 + 全量脱敏）

在 `internal/worker/daemon/daemon.go` 中新增纯函数 `resolveLogEventText(ev harnessruntime.Event) string`，仅在 `ev.Text == ""` 时为无文本的工具/子代理生命周期事件生成紧凑单行说明：

- **若 `ev.Text != ""`**：原样返回 `ev.Text`（100% 保持既有所有带文本事件的精确字节输出！）。
- **当 `ev.Kind == harnessruntime.EventToolExecutionStart` 且 `ev.Text == ""`**：
  - 若 `len(ev.ArgumentsJSON) > 0`，尝试解析为 `map[string]any`，按优先级提取首个非空字符串或标量字段：
    1. 命令类键 `"command"`、`"cmd"` → 格式化为 `"$ " + compactSingleLine(val, maxToolSummaryRunes)`；
    2. 路径/查询类键 `"path"`、`"file_path"`、`"target_file"`、`"file"`、`"pattern"`、`"query"`、`"url"`、`"recipient"`、`"question"`、`"reason"` → 格式化为 `compactSingleLine(val, maxToolSummaryRunes)`；
  - 若参数为空或未命中上述常用键且 `ev.ToolName != ""`，返回 `"▸ " + ev.ToolName`。
- **当 `ev.Kind == harnessruntime.EventToolExecutionComplete` 且 `ev.Text == ""` 且 `ev.ErrorMessage == ""`**：
  - 若 `ev.ToolName != ""`，返回 `"✓ " + ev.ToolName`（当 `ev.ErrorMessage != ""` 时保持 `Text == ""`，因为错误信息已在 `LogEvent.Error` 中承载）。
- **当 `ev.Kind` 为 `EventSubagentStarted` / `EventSubagentCompleted` / `EventSubagentFailed` 且 `ev.Text == ""` 且 `ev.SubagentName != ""`**：
  - 分别返回 `"▸ subagent " + ev.SubagentName`、`"✓ subagent " + ev.SubagentName`、`"✗ subagent " + ev.SubagentName`。
- 在 `Emit()` 构造 `logEv` 时统一调用：
  ```go
  Text: p.cfg.Redactor.Scrub(resolveLogEventText(ev)),
  ```
  因为 `logEv` 在写入 `.jsonl` 与投递 `PubSub` 之前一次性构造完成，归档文件与实时流天然保持 **100% 字节级一致**，且所有从 `ArgumentsJSON` 提取的命令行/路径中的敏感凭据均被 `Redactor` 自动替换为 `[redacted]`！

---

### Step 3：升级 `nodeLogPipeline` 支持非阻塞有序 PubSub 队列与并发安全增量快照上传

重构 `nodeLogPipeline`（第 `1542`–`1677` 行），严格分离三把职责清晰的同步原语，杜绝锁竞争与乱序覆盖：

1. **非阻塞有序 PubSub 发送协程 + 同步排空屏障**：
   - 字段设计：
     - `pubMu sync.Mutex`、`pubCond *sync.Cond`
     - `pubQueue []LogEvent`
     - `enqueuedSeq uint64`、`publishedSeq uint64`、`pubClosed bool`、`pubDone chan struct{}`
   - 当 `cfg.PubSub != nil` 时，在 `newNodeLogPipeline` 中启动单个后台 `pubsubLoop()` 协程：
     - 循环从 `pubQueue` 队首取出 `LogEvent`，释放 `pubMu` 后使用 `2 * time.Second` 超时调用 `p.cfg.PubSub.PublishEvent(pubCtx, p.cfg.PubSubName, p.cfg.Topic, item)`，完成后重新加锁递增 `publishedSeq` 并 `pubCond.Broadcast()`。
     - 入队保护：若极端慢网络下 `len(pubQueue) >= maxLogPubSubQueue`，对高频可丢弃增量帧（`strings.HasSuffix(logEv.Kind, "_delta") || logEv.Kind == "tool_shell_output"` 且 `logEv.EventID == ""`）跳过实时入队以避免撑爆内存；其余关键生命周期事件与带 `EventID` 事件正常入队。
   - **同步排空方法 `drainPubSub()`**：
     ```go
     func (p *nodeLogPipeline) drainPubSub() {
     	if p.cfg.PubSub == nil {
     		return
     	}
     	p.pubMu.Lock()
     	target := p.enqueuedSeq
     	for p.publishedSeq < target && !p.pubClosed {
     		p.pubCond.Wait()
     	}
     	p.pubMu.Unlock()
     }
     ```
     - 在 `Emit()` 末尾遇到 `sofa_checkpoint` 完成事件时调用 `p.drainPubSub()`；
     - 在 `FlushAndClose()` 中设置 `pubClosed = true`、`pubCond.Broadcast()` 并 `<-p.pubDone` 等待队列中所有剩余事件全部发送完毕后再返回！

2. **后台定时增量 `.jsonl` 快照上传 + `uploadMu` 串行化防旧盖新**：
   - 字段设计：
     - `uploadMu sync.Mutex`（**专门串行化所有 `BlobStore.Put` 调用，且锁顺序永远是：决不在持有 `p.mu` 时等待网络 I/O，或统一先获取 `uploadMu` 再短暂获取 `p.mu` 读取长度/文件状态，严禁交叉死锁！**）
     - `uploadedBytes int64`
     - `snapStop chan struct{}`、`snapDone chan struct{}`
   - 启动条件：当 `cfg.BlobStore != nil && blobStoreIsWritable(cfg.BlobStore) && p.filePath != "" && cfg.FlushInterval > 0` 时，启动后台 `snapshotLoop(cfg.FlushInterval)`：
     - 每次 `ticker.C` 触发时调用 `p.uploadSnapshot(false)`（`authoritative = false`）。
   - 统一上传辅助方法 `uploadSnapshot(authoritative bool)`：
     1. 获取 `p.uploadMu.Lock(); defer p.uploadMu.Unlock()`（保证后台快照、Checkpoint 快照与最终 `FlushAndClose` 上传严格按时间串行执行，绝不会出现慢的旧快照覆盖新的完整归档！）。
     2. 短暂加锁 `p.mu.Lock()`：
        - 若 `!authoritative && (p.closed || p.writtenBytes <= p.uploadedBytes)`：直接解锁返回（无新增脏字节零开销）；
        - 若 `p.cfg.BlobStore == nil || p.file == nil`：解锁返回；
        - 若 `!blobStoreIsWritable(p.cfg.BlobStore)`：若 `authoritative` 则 `p.recordUploadErr(...)`，解锁返回；
        - 记录当前 `targetBytes := p.writtenBytes`、`path := p.filePath`，调用 `_ = p.file.Sync()`（或确保 OS 页缓存可见），**立即释放 `p.mu.Unlock()`**（使运行中的 `Emit()` 写盘在 S3/网络上传期间零阻塞！）。
     3. 在 `p.mu` 锁外打开独立只读文件句柄 `rf, err := os.Open(path)`（避免在 Windows/Linux 上移动 `p.file` 的追加写游标！），使用 `io.LimitReader(rf, targetBytes)` 调用 `p.cfg.BlobStore.Put(uploadCtx, p.cfg.BlobKey, io.LimitReader(rf, targetBytes), "")`（`10s` 超时），随后关闭 `rf`。
     4. 重新短暂加锁 `p.mu.Lock()`：
        - 若 `err != nil`：仅当 `authoritative == true` 时调用 `p.recordUploadErr(err)`；
        - 若 `err == nil && targetBytes > p.uploadedBytes`：更新 `p.uploadedBytes = targetBytes`；
        - 释放 `p.mu.Unlock()`。
   - **`Emit()` 中的 `sofa_checkpoint` 分支**：先完成 `p.file.Write(line)` 并释放 `p.mu`，再调用 `p.uploadSnapshot(true)` 与 `p.drainPubSub()`。
   - **`FlushAndClose()` 关停顺序（防竞态铁律）**：
     1. 先关闭 `snapStop`（幂等 `sync.Once`）并等待 `<-p.snapDone` 退出后台定时协程；
     2. 获取 `p.uploadMu.Lock()`，再获取 `p.mu.Lock()` 标记 `p.closed = true`，释放 `p.mu.Unlock()` 后执行最后一次完整权威上传（此时不再有新写入，上传全部 `writtenBytes` 并在失败时记录 `uploadErr`），然后加 `p.mu` 关闭并删除临时文件 `p.file` / `p.filePath`，释放 `p.uploadMu.Unlock()`；
     3. 关闭并等待 `pubsubLoop` 排空全部已入队实时事件（`<-p.pubDone`）。

---

## 4. 必测 TDD Red → Green 用例与全绿验收门禁

新建 `internal/worker/daemon/daemon_live_log_test.go`，先编写以下 4 个失败单测再实现代码：

1. **`TestNodeLogPipeline_PeriodicSnapshotFlushWhileRunning`**：
   - 配置 `LogFlushInterval: 40 * time.Millisecond`，在 `NodeExecutor` 内发出 1 条日志后阻塞在 `<-allowFinish`（**不发 `sofa_checkpoint`、不结束节点**）；
   - 使用 `require.Eventually`（`500ms` 内）断言 `BlobStore.Get` 已经能读到包含该条日志文本的 `.jsonl` 快照；随后放行 `allowFinish` 完成节点，断言最终 `.jsonl` 完整包含全部事件且无重复行。
2. **`TestNodeLogPipeline_SynthesizesScrubbedToolSummaries`**：
   - 配置含敏感变量 `SECRET_TOKEN = "sk-live-secret-999"` 的节点任务，依次发出 `Text == ""` 的：
     - `EventToolExecutionStart`（`ToolName: "bash"`, `ArgumentsJSON: {"command": "curl -H 'Bearer sk-live-secret-999' https://example.com"}`）
     - `EventToolExecutionStart`（`ToolName: "edit_file"`, `ArgumentsJSON: {"path": "internal/foo/bar.go"}`）
     - `EventToolExecutionComplete`（`ToolName: "edit_file"`）
     - `EventSubagentStarted`（`SubagentName: "research"`）
   - 断言 PubSub 与 `.jsonl` 归档中的对应 `LogEvent.Text` 均非空（包含 `"$ curl"`、`"internal/foo/bar.go"`、`"✓ edit_file"`、`"research"`），**绝不包含明文 `"sk-live-secret-999"`（已被替换为 `"[redacted]"`）**，且 PubSub 与 `.jsonl` 每行字节完全相等。
3. **`TestNodeLogPipeline_NonBlockingPubSubPreservesOrderAndCheckpointBarrier`**：
   - 注入每次 `PublishEvent` 耗时 `25ms` 的慢速 `PubSubPublisher`，连续快速调用 `20` 次 `OnEvent`（`assistant_message_delta`），断言 `20` 次 `OnEvent` 调用总耗时 `< 50ms`（证明热路径完全非阻塞，远小于同步串行所需的 `500ms`）；
   - 紧接着发送 `sofa_checkpoint` 完成事件，断言在 `OnEvent` 返回的同一时刻，`pubsub.Records()` 已按严格顺序收齐全部 `21` 条事件。
4. **`TestNodeLogPipeline_SlowSnapshotNeverOverwritesFinalArchive`**：
   - 注入第一次 `BlobStore.Put` 故意阻塞 `80ms` 的包装存储，触发后台快照上传期间快速追加新日志并立即结束节点调用 `FlushAndClose()`，断言最终 `BlobStore` 中保存的是包含最后一行日志的完整版本，绝不会被较早的半截快照覆盖。

### 全绿验收命令

```bash
gofmt -w internal/worker/daemon/
go vet ./internal/worker/daemon/...
go test -race ./internal/worker/daemon/... -count=1
go test ./internal/server/... -count=1
```
