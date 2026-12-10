# 分片 161：`runner.StatusPaused`、`PauseRequested` 贯通与 worker daemon `pause_node` RPC

> **上位规范**：必须完整通读 [README.md](./README.md) Track B 章节与 [cooperative-pause-design.md](./cooperative-pause-design.md)（D2、D4、D5、D6、§5 时序）。
> **前置依赖**：`160`（`session.OutcomePaused`、`WorkSessionConfig.PauseRequested` 已存在）。

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. `internal/worker/runner`：新增 `StatusPaused`；`NodeExecutionRequest.PauseRequested func() bool` 并贯通到 `session.WorkSessionConfig.PauseRequested`；`worker_runner.go` 把 `session.OutcomePaused` 映射为 `NodeOutcome{Status: StatusPaused}`；
  2. `internal/worker/daemon`：新增 RPC `pause_node`（`PauseNodeRequest/Response`、`activeTask.pauseRequested`、处理器）；`runNodeTask` 把原子标志接到 `NodeExecutionRequest.PauseRequested`；
  3. `internal/actor/node`：**仅**给 `WorkerDispatcher` 接口加 `PauseNode` 方法、`daprWorkerDispatcher` 实现，并让所有测试替身（fake）实现它（让仓库保持可编译）。**不改** `NodeActor` 任何业务逻辑（留给 `162`）。
- **严禁触碰的禁区**：
  - 严禁修改 `NodeActor.PauseNode` / `ReportNodeOutcome` 等业务方法（`162`）；
  - 严禁修改 `internal/actor/run/**` 的生产代码（只允许修改其中实现了 `node.WorkerDispatcher` 的**测试替身**）；
  - 严禁复用 `abort_node` 或让 `pause_node` 取消任务 context；
  - 本分片预期无需修改 `contracts/actors/**`、`internal/actor/gen/{merge,registry}/**`；若评估后确需修改，按设计文档 §6.1 处理。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Modify | `internal/worker/runner/types.go` | `StatusPaused OutcomeStatus = "paused"`（紧邻 `StatusWaitingHuman`，约 L45–53）；`NodeExecutionRequest.PauseRequested func() bool \`json:"-"\``（约 L410 起的结构体末尾） |
| Modify | `internal/worker/runner/worker_runner.go` | Work 阶段 `session.WorkSessionConfig{...}`（约 L2002–2042）加 `PauseRequested: p.Req.PauseRequested`；结果 `switch`（约 L970–983）新增 `case session.OutcomePaused` |
| Modify | `internal/worker/daemon/daemon.go` | `PauseNodeRequest/Response`；`activeTask.pauseRequested *atomic.Bool`；`handlePauseNodeInvocation`；路由表加 `"pause_node"`；`handleStartNodeInvocation` 初始化标志；`runNodeTask` 设置 `execReq.PauseRequested` |
| Modify | `internal/actor/node/types.go` | `WorkerDispatcher` 接口（约 L324–327）加 `PauseNode` |
| Modify | `internal/actor/node/actor.go` | `daprWorkerDispatcher.PauseNode`（紧跟 `AbortNode`，约 L5233–5254 之后） |
| Modify | `internal/actor/node/node_test.go` | `fakeWorkerDispatcher`（约 L260–290）增加 `pauseCalls` 记录与 `PauseNode` 方法 |
| Modify | `internal/actor/run/real_node_wakeup_test.go` | `noopNodeWorkerDispatcher`（约 L44–51）增加 `PauseNode` 方法 |
| Create | `internal/worker/daemon/pause_node_test.go` | daemon 单测 |
| Modify | `internal/worker/runner/*_test.go`（新增 `pause_outcome_test.go`） | runner 单测 |

> 执行 `Select-String -Path internal -Recurse -Include *.go -Pattern 'AbortNode\(ctx context.Context, appID string'`，列出**所有**实现了 `AbortNode` 的类型，每个都要补 `PauseNode`（设计调研只发现上表三处：`daprWorkerDispatcher`、`fakeWorkerDispatcher`、`noopNodeWorkerDispatcher`；`slowWorkerDispatcher` 内嵌 `*fakeWorkerDispatcher` 自动获得）。`MergeWorkerDispatcher`（merge 包）是另一个接口，**不要碰**。

---

## 3. 核心契约与保姆级步骤

### 3.1 daemon 类型与路由（逐字）

```go
// PauseNodeRequest asks a running node task to hand in its work cooperatively.
type PauseNodeRequest struct {
    RunID    string `json:"run_id"`
    NodeAddr string `json:"node_addr"`
    Epoch    uint64 `json:"epoch"`
}

// PauseNodeResponse reports whether a live task for the exact epoch was found.
type PauseNodeResponse struct {
    Accepted bool `json:"accepted"`
}
```

- 放在 `AbortNodeRequest/Response`（约 L226–236）旁边。
- 路由表（`RegisterHandlers`，约 L636–645）增加 `"pause_node": d.handlePauseNodeInvocation`，并更新其上方注释里的路由列表。

### 3.2 `handlePauseNodeInvocation`

模板：`handleAbortNodeInvocation`（约 L1157–1184）。差异：

1. 同样校验：payload 非空、JSON 解码、`RunID`/`NodeAddr` 非空、`Epoch > 0`，错误文案与 abort 处理器**同构**（把 `abort` 换成 `pause`，以 abort 处理器真实文案为准逐字改写）。
2. `key := nodeTaskKey(RunID, NodeAddr, Epoch)`；`d.mu.Lock()` 下取 `d.nodeTasks[key]`。
3. 存在：`t.pauseRequested.Store(true)`；**不**调用 `t.cancel()`、**不**设置 `t.aborted`、**不**从 `nodeTasks` 删除；返回 `PauseNodeResponse{Accepted: true}`。
4. 不存在：返回 `PauseNodeResponse{Accepted: false}`，**不报错**。
5. `activeTask` 是**值类型**存入 map，因此新字段必须是指针：`pauseRequested *atomic.Bool`；在 `handleStartNodeInvocation`（约 L978–980）创建 `activeTask{...}` 时同时 `pauseRequested: &atomic.Bool{}`。`mergeTasks` 复用同一个 struct，其创建处**不要**初始化该字段（`nil` 即可，pause 只对 node task 生效；处理器里只查 `nodeTasks`）。

### 3.3 `runNodeTask` 接线

`runNodeTask` 的签名已按位置传入 `abortedFlag`。新增参数 `pauseFlag *atomic.Bool`（放在 `abortedFlag` 之后），`handleStartNodeInvocation` 调用处同步传入。构造 `runner.NodeExecutionRequest`（约 L1061–1104）时增加：

```go
PauseRequested: pauseFlag.Load,
```

（方法值，类型即 `func() bool`。）

### 3.4 runner 改动

1. `types.go`：
   ```go
   StatusPaused OutcomeStatus = "paused"
   ```
   `NodeExecutionRequest` 末尾追加 `PauseRequested func() bool \`json:"-"\``（该结构体若有 `json` 序列化用途，必须 `json:"-"`，函数字段不可序列化）。
2. `worker_runner.go`：
   - `RunWorkPhase` 调用处加 `PauseRequested: p.Req.PauseRequested`（只在 Work 阶段；QC/仲裁调用点**不加**）。
   - 结果 `switch workRes.Outcome.Status`（约 L970–983，`OutcomeWaitingHuman` 分支所在处）新增：
     ```go
     case session.OutcomePaused:
         // sofa_pause already persisted the checkpoint through OnCheckpointRequested.
         if err := r.persistQCLedger(ctx, req.Epoch, qcLedger); err != nil {
             return NodeOutcome{Status: StatusFailed, FailureReason: err.Error()}, err
         }
         return NodeOutcome{Status: StatusPaused}, nil
     ```
     **不要**再调用 `saveCheckpoint`（`sofa_pause` 的处理器已经通过 `OnCheckpointRequested` 保存过）。`persistQCLedger` 与 `OutcomeWaitingHuman` 分支（`worker_runner.go` 约 L976–978）一样**必须检查错误**：失败时返回 `NodeOutcome{Status: StatusFailed, FailureReason: err.Error()}, err`，保证跨 Epoch 的 QC 账本不丢。
   - 其他对 `session.OutcomeStatus` 的 `switch`（含 duo_review 路径）：执行 `Select-String -Path internal/worker -Recurse -Pattern 'OutcomeWaitingHuman'`，逐处确认 `OutcomePaused` 不会落入 `default` 的错误分支；Work 阶段之外不可能出现 `OutcomePaused`，若有 `default: return error`，保持不变即可。

### 3.5 `daprWorkerDispatcher.PauseNode`

整体拷贝 `AbortNode`（约 L5233–5254）并替换：方法名 `PauseNode`；请求/响应类型 `daemon.PauseNodeRequest/Response`；方法名字面量 `"pause_node"`；nil client 错误文案 `"node: dapr client unavailable for Worker pause_node"`；解码错误 `"decode pause_node response: %w"`。接口声明：

```go
PauseNode(ctx context.Context, appID string, req daemon.PauseNodeRequest) (daemon.PauseNodeResponse, error)
```

### 3.6 TDD 测试清单

**`internal/worker/daemon/pause_node_test.go`**（`package daemon_test`，模板：`TestWorkerDaemon_PingStartAbortEnvIsolationAndDualLogging` 的 abort 段，使用 `fakeService`、`invokeFakeHandler`、`funcNodeExecutor`、`fakeNodeReporter`）：

| 测试名 | 断言 |
| :--- | :--- |
| `TestWorkerDaemon_PauseNodeSetsFlagWithoutCancelling` | `NodeExecutor` 里循环读取 `req.PauseRequested()`；先断言为 `false`；调用 `pause_node` 后 `require.Eventually` 变 `true`；任务 context **未被取消**；执行体随后返回 `runner.NodeOutcome{Status: runner.StatusPaused}`，`fakeNodeReporter` 收到 1 份报告且 `Aborted == false`、`Outcome.Status == runner.StatusPaused` |
| `TestWorkerDaemon_PauseNodeUnknownTaskIsNotAnError` | 对不存在的 `(run,node,epoch)` 调用 → `Accepted == false`，无错误 |
| `TestWorkerDaemon_PauseNodeIsEpochFenced` | 任务 epoch=2 在跑，对 epoch=1 调用 → `Accepted == false` 且 `PauseRequested()` 仍为 `false` |
| `TestWorkerDaemon_PauseNodeIsIdempotent` | 连续调用两次均 `Accepted == true` |
| `TestWorkerDaemon_PauseNodeValidatesPayload` | 空 payload、缺 `RunID`、`Epoch == 0` 各返回错误 |

**`internal/worker/runner`**（新文件 `pause_outcome_test.go`，风格对齐同目录既有 `worker_runner` 测试；先 `Select-String -Path internal/worker/runner/*_test.go -Pattern 'RunWorkPhase|fakeHarness|scripted'` 找到现成的脚本化会话夹具复用）：

| 测试名 | 断言 |
| :--- | :--- |
| `TestWorkerRunner_PausedOutcomeMapsToStatusPaused` | 夹具让会话在 `PauseRequested() == true` 时调用 `sofa_pause` → `NodeOutcome.Status == StatusPaused`；检查点保存函数（`CheckpointFn`）恰好被调用 1 次；`DecisionRequest == nil` |
| `TestWorkerRunner_PauseRequestedNotWiredIntoQC` | QC 阶段 `PauseRequested` 为真时 QC 照常产出结论（D4） |

**`internal/actor/node`**：`fakeWorkerDispatcher` 增加：
```go
type pauseNodeCall struct{ appID string; req daemon.PauseNodeRequest }
// 字段 pauseCalls []pauseNodeCall；PauseNode 加锁追加并返回 daemon.PauseNodeResponse{Accepted: true}, nil
```
（`pauseNodeCall` 与现有 `abortNodeCall` 同文件同风格。）本分片不为它写业务测试，但 `go build ./... && go vet ./...` 必须通过。

### 3.7 验证与提交

```powershell
gofmt -w internal/worker internal/actor/node internal/actor/run
go vet ./...
go test ./internal/worker/... ./internal/actor/node/... ./internal/actor/run/... -count=1
go test ./... -count=1
git diff --name-only HEAD | Select-String -Pattern 'contracts/actors|internal/actor/gen/(merge|registry)|verification/tla|wontonsched'
```

最后一条默认预期无输出；若有输出，按 [设计文档 §6.1](./cooperative-pause-design.md) 评估处理（允许修改，但须重跑 TLC 并单独成片）。全绿后原子 `git commit` & `git push`，再进入 `162`。
