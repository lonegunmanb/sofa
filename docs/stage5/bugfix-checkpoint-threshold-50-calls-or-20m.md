# Stage 5 P0 改进：强制日记（`sofa_checkpoint`）改为 50 次工具调用或 20 分钟先到先得

> **优先级**：**P0（消除高频日记打断 Agent 思路与多余的远端 checkpoint 推送开销）**
> **编号**：`bugfix-checkpoint-threshold-50-calls-or-20m`
> **适用前置**：`047`（已合入 `main`）
> **面向开发与 QC Agent 的强制约束**：
> - 必须严格遵循 Red → Green TDD，使用可注入时钟（`Now func() time.Time`）测试 20 分钟时间阈值，绝不在单元测试里 `time.Sleep`。
> - 保持对既有 `checkpoint_every_rounds` HCL 字段的向后兼容（不破坏存量 `.sofa.hcl` 配置和 `.sofaplan` 反序列化）。

---

## 1. 现状痛点与根因

在当前实现中：
1. [internal/worker/spec/schema.go](../../internal/worker/spec/schema.go#L23) 定义了 `DefaultCheckpointRounds = 5`。
2. [internal/session/gates.go](../../internal/session/gates.go#L262-L264) 按回合计数 `roundsSinceCheckpoint >= checkpointEveryRounds`（5 轮）；
3. 真正导致高频打断的是 [internal/session/gates.go](../../internal/session/gates.go#L397-L398) 和 [gates.go](../../internal/session/gates.go#L526-L527)：
   ```go
   if g.checkpointEveryRounds > 0 && g.turnBusinessTools > g.checkpointEveryRounds*4 {
       g.checkpointPending = true
   }
   ```
   按默认值算即**单回合超过 20 次业务工具调用**就立刻锁死全部工具、强迫写日记并推送远端 Git checkpoint 分支。在现代 Agentic Loop 中读代码/改代码/跑测试一个正常步骤轻易超过 20 次工具调用，导致单个切片动辄被打断 20–34 次。

---

## 2. 冻结设计方案（50 次业务工具调用 OR 20 分钟，先到先得）

### 2.1 新默认常量与配置字段
1. **`internal/worker/spec/schema.go`**：
   - 新增常量：
     ```go
     DefaultCheckpointToolCalls = 50
     DefaultCheckpointInterval  = 20 * time.Minute
     ```
   - 在 `Config` 结构体中新增字段：
     ```go
     CheckpointToolCalls int           // 默认 50（正整数）
     CheckpointInterval  time.Duration // 默认 20m（正时长）
     ```
   - 在 `worker` 块允许属性表与 `dynamic_worker` 对象解码（[internal/worker/spec/object_decode.go](../../internal/worker/spec/object_decode.go)）中新增可选属性：
     - `checkpoint_every_tool_calls`（可选正整数，省略/`null` 默认 `50`，`<= 0` 或非整数报错）；
     - `checkpoint_interval`（可选正时长字符串，如 `"20m"`，省略/`null` 默认 `"20m"`，非法格式或 `<= 0` 报错）；
   - `checkpoint_every_rounds` 保留向后兼容（仍可解码与导出，但在 `GateController` 中当 `CheckpointToolCalls > 0 || CheckpointInterval > 0` 时，由新的双阈值逻辑主导，不再按 `checkpointEveryRounds*4` 的 20 次硬编码打断！）。
   - 同步更新 `internal/planner/export.go`（导出 `checkpoint_every_tool_calls` 与 `checkpoint_interval_nanoseconds` 或时长字符串）、`internal/applyeval/`（如动态 worker 对象解码复用 `DecodeWorkerObject` 则自动覆盖）与 `docs/hcl-contract.md`。

### 2.2 `internal/session/gates.go` — `GateController` 双条件先到先得状态机
1. 在 `GateControllerConfig` 中新增：
   ```go
   CheckpointToolCalls int              // 默认 0 表示不启用次数阈值；WorkerRunner 传入 spec 默认值 50
   CheckpointInterval  time.Duration    // 默认 0 表示不启用时间阈值；WorkerRunner 传入 spec 默认值 20m
   Now                 func() time.Time // 可注入时钟，默认 time.Now
   ```
2. 在 `GateController` 内部维护：
   - `businessToolsSinceCheckpoint int`（跨回合累计，直到 `sofa_checkpoint` 成功才清零！）
   - `lastCheckpointAt time.Time`（初始化为 `now()`，每次 `sofa_checkpoint` 成功时重置为 `now()`！）
3. **触发判定函数 `checkCheckpointDueLocked(now time.Time)`**：
   - 当 `g.checkpointToolCalls > 0 && g.businessToolsSinceCheckpoint >= g.checkpointToolCalls` → `g.checkpointPending = true`；
   - 当 `g.checkpointInterval > 0 && now.Sub(g.lastCheckpointAt) >= g.checkpointInterval` → `g.checkpointPending = true`；
   - 兼容老单测：仅当 `g.checkpointToolCalls == 0 && g.checkpointInterval == 0 && g.checkpointEveryRounds > 0` 时，才回退使用旧的 `roundsSinceCheckpoint >= checkpointEveryRounds` 与 `turnBusinessTools > checkpointEveryRounds*4` 逻辑（确保既有 `session_test.go` 用例零破坏！）。
4. **触发检查时机**：
   - 每次业务工具调用（`PreToolUse` / `WrapHostTool` 的 `HostToolBusiness`）完成计数递增后，以及 `PreToolUse` 入口判定时间是否已满 `CheckpointInterval`（若已满 20 分钟且非 `sofa_checkpoint`，立即置 `checkpointPending = true` 并拒绝本次业务工具，要求先写日记）；
   - 每次 `EndTurn()` 结束时同样检查一次 `checkCheckpointDueLocked(now)`。
5. **重置时机（`MarkCheckpointCompleted` / `sofa_checkpoint` 成功回调）**：
   - `g.checkpointPending = false`
   - `g.roundsSinceCheckpoint = 0`
   - `g.businessToolsSinceCheckpoint = 0`
   - `g.lastCheckpointAt = g.now()`

### 2.3 `internal/session/runner.go` & `internal/worker/runner/worker_runner.go` 透传
- `WorkSessionConfig` 新增 `CheckpointToolCalls int` 与 `CheckpointInterval time.Duration`（均透传给 `GateControllerConfig`）；
- `WorkerRunner.runWorkAttempt`（`worker_runner.go:1144`）将 `req.Worker.CheckpointToolCalls`（若为 0 则兜底 `workerspec.DefaultCheckpointToolCalls` = 50）与 `req.Worker.CheckpointInterval`（若为 0 则兜底 `workerspec.DefaultCheckpointInterval` = 20m）传入 `WorkSessionConfig`。

---

## 3. 精确文件改动范围

| 文件 | 变更说明 |
| :--- | :--- |
| `internal/worker/spec/schema.go` | 新增 `DefaultCheckpointToolCalls = 50`、`DefaultCheckpointInterval = 20 * time.Minute` 与 `checkpoint_every_tool_calls` / `checkpoint_interval` 解码校验 |
| `internal/worker/spec/object_decode.go` / `object_source.go` | `dynamic_worker` 对象式 worker 支持 `checkpoint_every_tool_calls` 与 `checkpoint_interval` |
| `internal/planner/export.go` | 导出上述两个字段至 `.sofaplan` |
| `internal/session/gates.go` | 实现累计业务工具数（50 次）与墙钟时间间隔（20 分钟）先到先得触发器及双重置；保留无新配置时的旧单测兼容路径 |
| `internal/session/runner.go` | `WorkSessionConfig` 透传 `CheckpointToolCalls` 与 `CheckpointInterval` |
| `internal/worker/runner/worker_runner.go` | `runWorkAttempt` 注入默认 `50` 与 `20m` |
| `docs/hcl-contract.md` | 文档化 `checkpoint_every_tool_calls`（默认 `50`）与 `checkpoint_interval`（默认 `"20m"`） |
| `internal/session/checkpoint_threshold_test.go`（新建）与 `internal/worker/spec/worker_test.go` | 覆盖 Red → Green TDD 矩阵 |

---

## 4. 强制 Red → Green TDD 测试清单

1. **次数先到**：设 `CheckpointToolCalls: 50, CheckpointInterval: 20*time.Minute`，模拟连续 49 次业务工具调用均不触发 `CheckpointPending()`；第 50 次调用后 `CheckpointPending() == true`，第 51 次业务工具被 Gate 2 拒绝；调用 `sofa_checkpoint` 后清零，再调 49 次不触发。
2. **跨回合累计**：第 1 回合 30 次、第 2 回合 20 次，累计满 50 次精准触发（不会因为换 turn 而重置为 0）。
3. **时间先到（注入假时钟）**：仅调用 2 次工具，推进假时钟 `19m59s` 不触发；推进到 `20m0s` 后，下一次业务工具调用被拦截触发 `CheckpointPending() == true`；调用 `sofa_checkpoint` 后计时器重置，再推进 `19m59s` 不触发。
4. **双重置验证**：时间先到触发并完成 `sofa_checkpoint` 后，之前的 30 次工具计数也一并清零，下一轮重新从 0 计满 50 次或 20 分钟。
5. **HCL 校验与导出**：`checkpoint_every_tool_calls = 0` / `-1` / `"50"` 报错；`checkpoint_interval = "0s"` / `"-5m"` / `"bad"` 报错；省略时默认 `50` 与 `20m`，可正常往返 `.sofaplan`。

---

## 5. 验收门禁

- `gofmt -l .` 输出为空
- `go vet ./...` 零告警
- `go test ./... -count=1` 全部通过
