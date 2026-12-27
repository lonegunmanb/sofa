# 分片 289b：`executor.proto` `StatusReport`、`LastAttemptReason` 与 `TaskWorker`/`sandbox.container` 端到端接线

> **上位规范**：执行本分片前必须完整通读 [nib-universal-platform-design.md](./nib-universal-platform-design.md)（§3.3、§3.4、§4.1）与前置分片 [287-builtin-sandbox-container-executor.md](./287-builtin-sandbox-container-executor.md)、[289a-task-actor-readiness-and-worker-loss-tla.md](./289a-task-actor-readiness-and-worker-loss-tla.md)。
> **所属阶段**：Stage 17 Track C（`RequeueOnWorkerLoss` + `Readiness` 第 2 片：将 `289a` 已证明的 `TaskActor` 能力通过 `executor.proto`、Dispatcher、TaskWorker 与 `sandbox.container` 端到端打通）
> **前置依赖**：`287`、`288a`、`289a`。
> **工作量预算**：`C=2, B=2 (executor.proto gRPC 边界 + TaskWorker/Dispatcher/container 接线), L=3 (executor.proto/spi.go/convert.go/plugin.go/worker/{types,handlers,adapters,execute}.go/dispatcher.go/container/probe.go/cmd/sofa-executor 局部增量 ≈ 380 新增 LOC), S=2 (密钥键值脱敏、租约围栏校验、不破坏存量 Runtime/TaskClient mock), G=2 (protoc 重新生成与跨进程 gRPC 流式回归) => SWU=11`（上限 `<=12`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. **在 `executor.proto` 增量新增 `AssignedTask.last_attempt_reason` 与 `ExecuteEvent.status_report` 并接入 `process/{convert,plugin}.go`**：
     - 在 `nib/proto/nib/executor/v1/executor.proto`：
       - `AssignedTask` 新增 `string last_attempt_reason = 13;`；
       - `ExecuteEvent.kind` 新增 `StatusReport status_report = 4;`；
       - 新增消息：
         ```protobuf
         message StatusReport {
           string task_id = 1;
           uint64 generation = 2;
           uint64 attempt = 3;
           bool ready = 4;
           string message = 5;            // 对应 grpccontrol freeTextFields 字段 5
           map<string, string> annotations = 6;
         }
         ```
       - 运行 `protoc` 重新生成 `nib/pkg/nibexecutor/v1/{executor.pb.go, executor_grpc.pb.go}`；
       - 在 `nib/worker/executor/grpccontrol/control.go` 的 `freeTextFields` 新增 **`"nib.executor.v1.StatusReport": {5: true}`** 与 **`"nib.executor.v1.AssignedTask": {13: true}`**（防止 `dispatcher.go:1178` 诊断原因或 `StatusReport.Message` 中含非 UTF-8 字节导致拦截器拒绝派发，同时严格保持 `annotations` 键值 UTF-8 校验）；同步在 `grpccontrol/control_test.go` 补充单测；
     - 在 `nib/worker/executor/spi.go`：
       - `AssignedTask` 新增 `LastAttemptReason string \`json:"last_attempt_reason,omitempty"\``；
       - 新增**可选扩展接口 `ReadinessRuntime`**（**严禁修改 `Runtime` 既有方法签名**，零破坏全仓存量测试桩）：
         ```go
         type ReadinessRuntime interface {
             ReportReadiness(ctx context.Context, ready bool, message string, annotations map[string]string) error
         }
         ```
     - 在 `nib/worker/executor/process/convert.go`（`L13-32` `taskToProto`）：填充 `LastAttemptReason: strings.ToValidUTF8(task.LastAttemptReason, "\uFFFD")`；
     - 在 `nib/worker/executor/process/plugin.go`（`L445`, `L453`, `L490-499`）：
       - 在 `Execute`（`L445`）将 `readiness, _ := rt.(executor.ReadinessRuntime)` 透传给 `collectExecution`（`L453`）；
       - 在 `collectExecution` 调用 `outcomeFromEvent(result.event)` 之后，若 `sr := result.event.GetStatusReport(); sr != nil`：校验 `(sr.GetTaskId() == "" || sr.GetTaskId() == task.TaskID)`、`(sr.GetGeneration() == 0 || sr.GetGeneration() == task.Generation)`、`(sr.GetAttempt() == 0 || sr.GetAttempt() == task.Attempt)`（错配仅记 warn 忽略）；若 `readiness != nil` 则以**由入参 `ctx` 派生的** `callCtx, cancel := context.WithTimeout(ctx, protocol.DefaultStepRPCTimeout)` 调用 `readiness.ReportReadiness(callCtx, sr.GetReady(), sr.GetMessage(), maps.Clone(sr.GetAnnotations()))`（瞬时 RPC 错或 stale 仅记 warn，绝不中断在途 `Execute` 流）；
     - 在 `cmd/sofa-executor/main.go`（`L460` `assignedTaskFromRequest`）透传 `LastAttemptReason: task.GetLastAttemptReason()`。
  2. **打通 `Dispatcher -> TaskWorker -> TaskActor.ReportReadiness` 与 `sandbox.container` 探针上报**：
     - **`LastAttemptReason` 全链路透传**：
       - `nib/worker/types.go`：`StartTaskReq` 新增 `LastAttemptReason string \`json:"last_attempt_reason,omitempty"\``；
       - `nib/server/dispatcher.go`（`L1225-1246` `buildStartTaskReq`）：透传 `LastAttemptReason: taskResp.LastAttemptReason`；
       - `nib/worker/handlers.go`（`assignedTaskFromReq`）：透传 `LastAttemptReason: req.LastAttemptReason`；
     - **可选 `TaskReadinessClient` 与防密钥键/值泄漏的 `taskRuntime.ReportReadiness`（零破坏存量 `TaskClient` 测试桩）**：
       - 在 `nib/worker/types.go` 新增可选子接口 `type TaskReadinessClient interface { ReportReadiness(ctx context.Context, req *task.ReportReadinessReq) (*task.ReportReadinessResp, error) }`（**不修改 `TaskClient` 既有 7 个方法**）；
       - 在 `nib/worker/adapters.go` 为 `DaprTaskClient` 实现 `ReportReadiness(ctx, req)`（判空 `if req == nil` 返回错误，并加编译期断言 `var _ TaskReadinessClient = DaprTaskClient{}`）；
       - 在 `nib/worker/execute.go` 为 `*taskRuntime`（使用真实字段 `r.worker`、`r.active`、`r.secrets`、`r.assign`）实现 `var _ executor.ReadinessRuntime = (*taskRuntime)(nil)`：
         1. 若 `r == nil || r.worker == nil || r.worker.opts.Tasks == nil` 返回 `nil`；若 `client, ok := r.worker.opts.Tasks.(TaskReadinessClient); !ok` 返回 `nil`；
         2. 若 `r.active != nil && r.worker.stopRequested(r.active)` 立即返回围栏拒绝错误（阻止已取消/已围栏尝试继续上报）；
         3. 清洗 `message`：`msg := strings.ToValidUTF8(message, "\uFFFD")`，若 `r.secrets != nil` 再经 `r.secrets.ScrubStrict(msg)`；
         4. **深拷贝并阻断 `annotations` 键/值双向密钥外泄**：`len(annotations) > 0` 时分配新 map（绝不修改调用方入参），逐项检查 `!utf8.ValidString(k)` 或 **`r.secrets != nil && r.secrets.Scrub(k) != k`**（复用 `resolver.go:565` `scrubJSONMap` 策略，封堵以 `sk-...`/`ghp_...`/`AKIA...` 等 token 作 annotation key 的外泄通道且不误伤合法短键）→ 直接返回不含明文的拒绝错误；每个 value 依次经 `strings.ToValidUTF8(v, "\uFFFD")` 与 `if r.secrets != nil { v = r.secrets.ScrubStrict(v) }`；
         5. 计算时间戳：`now := time.Now().UTC()`，若 `r.worker.opts.Clock != nil { now = r.worker.opts.Clock().UTC() }`；
         6. 发起 `client.ReportReadiness(ctx, &task.ReportReadinessReq{TaskID: r.assign.TaskID, Generation: r.assign.Generation, Attempt: r.assign.Attempt, LeaseID: r.assign.LeaseID, Ready: ready, Message: msg, Annotations: scrubbedAnnotations, ReportedAt: now})`，严格判空 `if resp == nil || !resp.Accepted` 返回可读错误（绝不对 nil `resp` 解引用 panic）；
     - **`sandbox.container` 探针直接接入 `executor.ReadinessRuntime`（`nib/worker/executor/container/probe.go` + `executor_test.go`）**：
       - 删除 `287` 临时消费者侧 3 参 `ReadinessReporter` 接口，改为在 `probe.go` 直接断言 `rt.(executor.ReadinessRuntime)` 并调用 `reporter.ReportReadiness(tickCtx, ready, summary, nil)`（保留发 `nib.task.readiness` 事件）；同步更新 `nib/worker/executor/container/executor_test.go` 中的测试桩实现 4 参 `executor.ReadinessRuntime`。
  3. **端到端与安全单测覆盖**：
     - 在 `nib/worker/executor/process/{helper_test.go, process_test.go}` 新增 `ExecuteEvent_StatusReport` 跨进程流式上报、`LastAttemptReason` 透传与不匹配 `task_id`/`attempt` 忽略单测；
     - 在 `nib/worker/readiness_bridge_test.go` 新增单测：验证 `taskRuntime.ReportReadiness` 租约填充、`message`/`annotations` 值 `ScrubStrict` 脱敏、**annotation key 含密钥拒绝**、调用方 map 不可变性、nil `secrets`/`Clock` 安全、已围栏/已停止短路、`DaprTaskClient.ReportReadiness` 及 `sandbox.container` `ReadinessProbe` 端到端驱动 `TaskActor.Ready` 翻转。
- **严禁触碰的禁区**：
  - 严禁修改既有 `executor.Runtime` 或 `worker.TaskClient` 接口签名（全部采用可选子接口扩展，零改动存量测试桩）；
  - 严禁修改 `TaskActor` 领域状态机或 TLA+ 规约（已由 `289a` 冻结验证）；
  - 严禁 `nib/...` 导入 `internal/...`。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Modify | `nib/proto/nib/executor/v1/executor.proto` | 新增 `AssignedTask.last_attempt_reason = 13`、`ExecuteEvent.status_report = 4` 与 `StatusReport` 消息 |
| Modify | `nib/pkg/nibexecutor/v1/executor.pb.go` | 由 `protoc` 重新生成（严禁手改） |
| Modify | `nib/pkg/nibexecutor/v1/executor_grpc.pb.go` | 由 `protoc` 重新生成（严禁手改） |
| Modify | `nib/worker/executor/grpccontrol/control.go` | `freeTextFields` 新增 `"nib.executor.v1.StatusReport": {5: true}` 与 `"nib.executor.v1.AssignedTask": {13: true}` |
| Modify | `nib/worker/executor/grpccontrol/control_test.go` | 补充 `StatusReport.Message`/`AssignedTask.LastAttemptReason` 修复与 `Annotations` UTF-8 校验用例 |
| Modify | `nib/worker/executor/spi.go` | `AssignedTask` 新增 `LastAttemptReason`；新增可选接口 `ReadinessRuntime` |
| Modify | `nib/worker/executor/process/convert.go` | `L13-32` `taskToProto` 透传 `strings.ToValidUTF8(task.LastAttemptReason, "\uFFFD")` |
| Modify | `nib/worker/executor/process/plugin.go` | `L445`/`L453`/`L490-499` 将 `ReadinessRuntime` 传入 `collectExecution` 并以 `ctx` 派生超时转发 `StatusReport` |
| Modify | `nib/worker/executor/process/helper_test.go` | 辅助测试插件新增 `StatusReport` 发射与 `LastAttemptReason` 回显模式 |
| Modify | `nib/worker/executor/process/process_test.go` | 覆盖 `StatusReport` 跨进程上报、`LastAttemptReason` 透传与错配忽略用例 |
| Modify | `nib/server/dispatcher.go` | `L1225-1246` `buildStartTaskReq` 透传 `taskResp.LastAttemptReason` |
| Modify | `nib/worker/types.go` | `StartTaskReq` 新增 `LastAttemptReason`；新增可选接口 `TaskReadinessClient` |
| Modify | `nib/worker/handlers.go` | `assignedTaskFromReq` 拷贝 `LastAttemptReason` 至 `AssignedTask` |
| Modify | `nib/worker/adapters.go` | `DaprTaskClient` 实现 `ReportReadiness`（含 `req == nil` 校验与接口断言） |
| Modify | `nib/worker/execute.go` | `taskRuntime` 实现 `ReadinessRuntime`（围栏校验、键/值双向防密钥外泄、深拷贝与 nil 安全） |
| Modify | `nib/worker/executor/container/probe.go` | 删除临时本地 `ReadinessReporter`，改为直接调用 `rt.(executor.ReadinessRuntime)` |
| Modify | `nib/worker/executor/container/executor_test.go` | 更新就绪探针测试桩实现 4 参 `executor.ReadinessRuntime` |
| Modify | `cmd/sofa-executor/main.go` | `L460` `assignedTaskFromRequest` 透传 `LastAttemptReason` |
| Create | `nib/worker/readiness_bridge_test.go` | 覆盖密钥键/值防护、map 不可变、nil/围栏安全、`DaprTaskClient` 与 `sandbox.container` 端到端闭环 |

---

## 3. 实施要点与验收门禁

1. **零破坏扩展与键值双向防泄漏铁律**：所有新增/修改生产函数严格满足 `funlen <= 80`、`gocognit <= 30`；`ReadinessRuntime` 与 `TaskReadinessClient` 均为可选子接口，存量测试桩零改动；`taskRuntime.ReportReadiness` 必须同时阻断含密钥的 `annotations` key（`Scrub(k) != k`）并对 `message` 与所有 value 执行 `ToValidUTF8` + `ScrubStrict` 脱敏，且严格判空 `r`/`r.worker`/`r.secrets`/`Clock`/`resp`；`plugin.go` `collectExecution` 必须由 `ctx` 派生有界超时上下文，且失败仅记警告绝不误杀在途 `Execute` 流。
2. **验收命令**：
   - `go test -race ./nib/worker/... ./nib/server/... ./cmd/sofa-executor/...`
   - `go run ./cmd/nibboundary ./nib/...`
   - `go run ./scripts/check-go-quality.go`
