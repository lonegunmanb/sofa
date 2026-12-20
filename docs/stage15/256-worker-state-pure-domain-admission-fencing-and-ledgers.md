# 分片 256：`nib/worker/gen/workerstate/domain` 纯函数领域状态机与双有界账本（`hookspurity` 全门禁）

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [task-dispatch-formal-hardening-design.md](./task-dispatch-formal-hardening-design.md)（尤其是 §3.3）。
> **所属阶段**：阶段 B（工具链小步扩展 & `TaskWorker` 接单/Fencing/去重纯状态机）
> **前置依赖**：`255`。
> **工作量预算**：`C=3, B=1, L=1 (纯新包，对照吸收 assignments.go 111 + pause_handoff.go 182 + handlers/worker 状态转移逻辑 ≈650 LOC), S=4, G=0 => SWU=9`（上限 `<=10`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  新建 100% 纯函数、零 I/O、零并发原语、可 `json.Marshal`（兼容 `-tags with_tla`）、受 `cmd/hookspurity`（`HP001`–`HP005`）与 `cmd/nibboundary`（`[NIB001]`/`[NIB002]`）双重锁定的 `TaskWorker` 领域状态机包 `nib/worker/gen/workerstate/domain`：
  1. **纯值状态、零指针 receiver 写方法与零反射深拷贝 `State.Clone()`**：
     - 建模当前 `ProcessID`、`ProcessEpoch`、`MaxConcurrency`、`Active`（两阶段 `PhaseReserving` / `PhaseRunning` 及暂停/中止状态）、有界 `CompletedLedger` 幂等去重环形账本（`LeaseID` 与 `(TaskID, Generation, Attempt)` 双索引，内部索引 map 非导出以保证 `json.Marshal` 可序列化）、以及严格 FIFO 的有界 `PauseHandoffLedger`（有序切片 `Entries` + 非导出索引 map，彻底杜绝删除后环形淘汰乱序与 `with_tla` 序列化失败）；
     - 零值 `State{}` 安全容忍（fail-closed 拒绝空 `ProcessID`，绝不 nil map panic）；
     - 互不相交的 `ActiveKey(leaseID, attempt)` 命名空间，杜绝空 `LeaseID` 下多 attempt 静默覆写；
  2. **完整 11 个包级纯转移函数（全部返回全覆盖 `Verdict` 枚举 + 精确定义的结果 DTO）**：
     `Init`、`BeginReserve`、`CommitLaunch`、`RollbackReserve`、`SelfFenceRotate`、`CheckPing`、`RequestAbort`、`RequestPause`、`RecordPauseCheckpoint`、`CheckDecisionTarget`、`SettleActive`；
  3. **同步更新 `tests/arch/testdata/nib_dependency_snapshot.json`**，并编写覆盖主流程、错误流程、对抗边缘与安全隔离的 22 条绵密单元测试。
- **严禁触碰的禁区**：
  - **严禁导入 `net/http`、`sync`、`context`、`os`、`time.Now()`、`github.com/google/uuid`、`nib/turnrt` 或任何 `sofa/internal/...`**（`net/http` 会直接触发 `HP002`，HTTP 状态码必须使用纯整数常量 `200`/`409`/`502`/`504`！）；
  - **严禁在 `State`、`CompletedLedger`、`PauseHandoffLedger` 或任何带 slice/map 字段的类型上声明哪怕 1 个指针 receiver 方法**（`tools/linters/hookspurity/analyzer.go:364-424` 会将该类型整类判为 `serviceType` 并对所有 slice/map 字段与写入全量报 `[HP005]`！所有只读方法如 `Clone`/`Matches`/`Lookup` 使用**值 receiver**，所有写操作一律写成**包级函数接收 `*State` / `*CompletedLedger` / `*PauseHandoffLedger` 参数**！）；
  - **严禁导出任何以 struct 为 key 的 map 字段**（`nib/turnrt/trace_tla.go:31-34` 调 `json.Marshal` 遇到 struct-key map 会静默失败丢弃整条 TLA trace！索引 map 一律非导出）；
  - 严禁修改 `nib/worker/worker.go`、`handlers.go`、`execute.go`、`assignments.go`、`pause_handoff.go`（留给分片 `258`–`259`）；
  - 严禁创建 `nib/contracts/workerstate/`（留给分片 `257`）；
  - 每个生产函数严格遵守 `funlen <= 80`、`gocognit <= 30`，且所有导出符号必须设计为在分片 `257`–`259` 自然可达（零 `deadcode` 隐患）。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Create | `nib/worker/gen/workerstate/domain/types.go` | `EntryPhase`、全部 8 个 `Outcome` 枚举、HTTP 状态整数常量、全部 11 组 Req/Resp DTO、`ActiveKey`、`ActiveEntry`、`State`、`NewState` 与手写零反射 `State.Clone()` |
| Create | `nib/worker/gen/workerstate/domain/ledgers.go` | 纯值化、可 `json.Marshal`、零指针 receiver 的 `CompletedLedger`（值 receiver `Matches`/`Clone` + 包级函数 `recordCompleted`/`resetCompleted`）与严格 FIFO `PauseHandoffLedger`（值 receiver `Lookup`/`Clone` + 包级函数 `recordPauseHandoff`/`removePauseHandoff`/`resetPauseHandoff`） |
| Create | `nib/worker/gen/workerstate/domain/transitions.go` | `Init`、`BeginReserve`、`CommitLaunch`、`RollbackReserve`、`SelfFenceRotate` 5 个核心接单/轮转包级纯转移函数 |
| Create | `nib/worker/gen/workerstate/domain/control.go` | `CheckPing`、`RequestAbort`、`RequestPause`、`RecordPauseCheckpoint`、`CheckDecisionTarget`、`SettleActive` 6 个控制与收口包级纯转移函数（含确定性排序 `matchControlActive`） |
| Create | `nib/worker/gen/workerstate/domain/domain_test.go` | 22 条四维绵密单元测试（主流程、错误流程、对抗边缘、安全隔离 + `Clone()` 隔离性 + `json.Marshal` 序列化验证） |
| Update | `tests/arch/testdata/nib_dependency_snapshot.json` | 运行 `go test ./tests/arch -run TestNibDependencyGraphSnapshot -update` 纳入新纯域包 |

---

## 3. 保姆级实施步骤与精确契约

### 步骤 3.1：`nib/worker/gen/workerstate/domain/types.go`（零 `HP001`–`HP005` 违规，全量 DTO 精确定义）

1. **常量与 `ActiveKey` 互不相交命名空间**：
   ```go
   const (
       DefaultLedgerLimit   = 4096
       HTTPStatusOK         = 200
       HTTPStatusConflict   = 409
       HTTPStatusBadGateway = 502
       HTTPStatusTimeout    = 504
   )

   // ActiveKey builds a collision-free map key for st.Active.
   // Lease-bearing and lease-less attempts use disjoint prefixes so two concurrent
   // attempts of the same TaskID without LeaseID never overwrite each other.
   func ActiveKey(leaseID string, attempt AttemptIdentity) string {
       if leaseID != "" {
           return "lease:" + leaseID
       }
       return fmt.Sprintf("attempt:%s|g%d|a%d", attempt.TaskID, attempt.Generation, attempt.Attempt)
   }
   ```
2. **阶段与全部 8 组 `Outcome` 枚举**（为分片 `257` `Eval` 开关直接对齐，零多余死枚举）：
   - `EntryPhase`: `PhaseReserving = "RESERVING"`, `PhaseRunning = "RUNNING"`
   - `InitOutcome`: `InitApplied = "applied"`, `InitRejected = "rejected"`
   - `ReserveOutcome`: `ReserveAccepted`, `ReserveDuplicate`, `ReserveStaleProcess`, `ReserveCapacityFull`, `ReserveUnsupportedExecutor`, `ReserveInvalidInput`
   - `CommitOutcome`: `CommitAccepted`, `CommitFenced`, `CommitAborted`, `CommitMissing`
   - `RollbackOutcome`: `RollbackReleased`, `RollbackIgnored`
   - `ControlOutcome`: `ControlMatched`, `ControlNotFound`, `ControlStaleProcess`, `ControlRetained`, `ControlAmbiguous`
   - `CheckpointOutcome`: `CheckpointRecorded = "recorded"`, `CheckpointIgnored = "ignored"`
   - `SettleOutcome`: `SettleCompleted`, `SettleSuppressed`, `SettleFenced`, `SettleNotFound`
   - `RotateOutcome`: `RotateApplied`, `RotateRejected`
3. **核心状态结构体（去掉无写入方的死字段 `Fenced`/`SuppressCompletion`；`State` 仅声明值 receiver `Clone()`）**：
   ```go
   type AttemptIdentity struct {
       TaskID     string `json:"task_id"`
       Generation uint64 `json:"generation"`
       Attempt    uint64 `json:"attempt"`
   }

   type ActiveEntry struct {
       Key              string     `json:"key"`
       ProcessID        string     `json:"process_id"`
       LeaseID          string     `json:"lease_id,omitempty"`
       TaskID           string     `json:"task_id"`
       Generation       uint64     `json:"generation"`
       Attempt          uint64     `json:"attempt"`
       Phase            EntryPhase `json:"phase"`
       Paused           bool       `json:"paused,omitempty"`
       PauseEpoch       uint64     `json:"pause_epoch,omitempty"`
       PauseAccepted    bool       `json:"pause_accepted,omitempty"`
       PauseErrReason   string     `json:"pause_err_reason,omitempty"`
       PauseErrTimedOut bool       `json:"pause_err_timed_out,omitempty"`
       Aborted          bool       `json:"aborted,omitempty"`
   }

   type State struct {
       ProcessID      string             `json:"process_id"`
       ProcessEpoch   uint64             `json:"process_epoch"`
       MaxConcurrency int                `json:"max_concurrency"`
       Active         map[string]ActiveEntry `json:"active,omitempty"`
       Completed      CompletedLedger    `json:"completed"`
       PauseHandoffs  PauseHandoffLedger `json:"pause_handoffs"`
   }
   ```
   - `NewState(processID string, maxConcurrency, ledgerLimit int) State`（由 `Init` 内部调用，零 `deadcode`）：`maxConcurrency <= 0` 取 `1`；`ledgerLimit <= 0` 取 `DefaultLedgerLimit`；初始化空 `Active` 与双账本；
   - `func (s State) Clone() State`（值 receiver）：安全容忍零值 `State{}`（不 panic），逐字段深拷贝 `Active` map、`Completed.Clone()`、`PauseHandoffs.Clone()`。
4. **全部 10 组纯 Req/Resp DTO 精确字段表（每组 `*Resp` 均携带 `Outcome` 枚举字段，为分片 `257` `actorspec.DomainResp` 与 `258`/`259` 消除一切猜测）**：
   - `InitReq{ProcessID string, MaxConcurrency int, LedgerLimit int}` / `InitResp{Outcome InitOutcome, ProcessID string, MaxConcurrency int, ProcessEpoch uint64}`
   - `BeginReserveReq{ProcessID, LeaseID, TaskID string, Generation, Attempt uint64, ExecutorSupported bool, Key string `json:"-"`}` / `BeginReserveResp{Outcome ReserveOutcome, Key, ProcessID string, Duplicate bool}`
   - `CommitLaunchReq{ProcessID, Key string}` / `CommitLaunchResp{Outcome CommitOutcome, Key, ProcessID string, AlreadyPaused bool, PauseEpoch uint64}`
   - `RollbackReserveReq{ProcessID, Key string}` / `RollbackReserveResp{Outcome RollbackOutcome, Released bool}`
   - `SelfFenceRotateReq{NewProcessID string}` / `SelfFenceRotateResp{Outcome RotateOutcome, OldProcessID, NewProcessID string, ProcessEpoch uint64, FencedKeys []string}`
   - `CheckPingReq{ProcessID string}` / `CheckPingResp{Outcome ControlOutcome, ProcessID string, ActiveCount int}`
   - `ControlReq{ProcessID, LeaseID, TaskID string, Generation, Attempt uint64, Key string `json:"-"`}` / `ControlResp{Outcome ControlOutcome, ProcessID, MatchedKey string, Phase EntryPhase, PauseEpoch uint64, Retained *PauseHandoffResult}`
   - `RecordPauseCheckpointReq{ProcessID, Key string, PauseEpoch uint64, Accepted bool, ErrReason string, TimedOut bool}`（**脱敏契约**：调用方传入 `ErrReason` 前必须已完成 `secrets.ScrubStrict` 脱敏！）/ `RecordPauseCheckpointResp{Outcome CheckpointOutcome, Recorded bool}`
   - `DecisionTargetReq{ProcessID, LeaseID, TaskID string, Generation, Attempt uint64}` / `DecisionTargetResp{Outcome ControlOutcome, ProcessID, MatchedKey string}`
   - `SettleActiveReq{ProcessID, Key string, MarkFenced, SuppressCompletion bool}` / `SettleActiveResp{Outcome SettleOutcome, Removed bool, Handoff *PauseHandoffResult}`

### 步骤 3.2：`nib/worker/gen/workerstate/domain/ledgers.go`（零 `HP005` + 可 `json.Marshal` + 严格 FIFO）

> **铁律**：`CompletedLedger` 与 `PauseHandoffLedger` **严禁声明任何指针 receiver 方法**！只读方法（`Matches`、`Lookup`、`Clone`）使用**值 receiver**，写操作全部写成包级函数接收指针参数！

1. **`CompletedLedger`**（对齐 `nib/worker/assignments.go:61-74`）：
   ```go
   type CompletedRecord struct {
       ProcessID string          `json:"process_id"`
       LeaseID   string          `json:"lease_id,omitempty"`
       Attempt   AttemptIdentity `json:"attempt"`
   }

   type CompletedLedger struct {
       Limit     int                    `json:"limit"`
       Next      int                    `json:"next"`
       Records   []CompletedRecord      `json:"records,omitempty"`
       byLease   map[string]int         // unexported -> json.Marshal safe
       byAttempt map[AttemptIdentity]int // unexported -> json.Marshal safe
   }
   ```
   - `func (l CompletedLedger) Matches(processID, leaseID string, attempt AttemptIdentity) bool`：查 `l.byLease[leaseID]` 与 `l.byAttempt[attempt]`（先确认索引有效且 `l.Records[idx].ProcessID == processID`；零值 `CompletedLedger{}` 安全返回 `false`）；
   - `func (l CompletedLedger) Clone() CompletedLedger`：深拷贝 `Records`、`byLease`、`byAttempt`；
   - 包级写函数 `recordCompleted(l *CompletedLedger, processID, leaseID string, attempt AttemptIdentity)`：若 `l.Limit <= 0` 自动置 `DefaultLedgerLimit` 并初始化 nil map；已 `Matches` 则幂等返回；未满追加，已满按 `l.Next` 覆盖最老槽位并仅在 `byLease[old.LeaseID] == slot` / `byAttempt[old.Attempt] == slot` 时删除旧索引；
   - 包级写函数 `resetCompleted(l *CompletedLedger)`：重置 `Records = nil, Next = 0` 并 `clear(byLease)` / `clear(byAttempt)`。
2. **`PauseHandoffLedger`**（严格 FIFO 有序切片，彻底消灭 `pause_handoff.go:129-133` 删除后环形淘汰乱序 bug！）：
   ```go
   type PauseHandoffKey struct {
       ProcessID  string `json:"process_id"`
       LeaseID    string `json:"lease_id,omitempty"`
       TaskID     string `json:"task_id"`
       Generation uint64 `json:"generation"`
       Attempt    uint64 `json:"attempt"`
   }

   type PauseHandoffResult struct {
       Accepted   bool   `json:"accepted"`
       HTTPStatus int    `json:"http_status"`
       Reason     string `json:"reason,omitempty"`
   }

   type PauseHandoffEntry struct {
       Key    PauseHandoffKey    `json:"key"`
       Result PauseHandoffResult `json:"result"`
   }

   type PauseHandoffLedger struct {
       Limit   int                      `json:"limit"`
       Entries []PauseHandoffEntry      `json:"entries,omitempty"`
       byKey   map[PauseHandoffKey]int  // unexported -> json.Marshal safe
   }
   ```
   - `PauseHandoffResult` 值方法 `NormalizedStatus() int`（`Accepted` -> `200`，否则 `>= 400` 原样返回，否则 `502`）与 `NormalizedReason() string`（`!Accepted && Reason == ""` -> `"pause checkpoint handoff was not confirmed"`）；两者在 `SettleActive` 构造留存结果时复用（零 `deadcode`）；
   - `func (l PauseHandoffLedger) Lookup(key PauseHandoffKey) (PauseHandoffResult, bool)`：
     1. 精确匹配优先：`if idx, ok := l.byKey[key]; ok { return l.Entries[idx].Result, true }`；
     2. 模糊回退（对齐 `nib/worker/pause_handoff.go:92-117`，仅当 `key.LeaseID != "" || key.Attempt != 0`）：**逆序遍历有序切片 `for i := len(l.Entries) - 1; i >= 0; i--`**（100% 确定性，最近写入优先，禁止遍历 map！），比对 `ProcessID`/`TaskID`/`Generation` 及非空 `LeaseID`/非零 `Attempt`；
   - `func (l PauseHandoffLedger) Clone() PauseHandoffLedger`：深拷贝 `Entries` 与 `byKey`；
   - 包级写函数 `recordPauseHandoff(l *PauseHandoffLedger, key PauseHandoffKey, res PauseHandoffResult)`：已存在则原地更新 `Entries[idx].Result`；不存在时若 `len(Entries) >= limit` 弹出队首 `Entries[0]`（最老条目）并重建下标，追加新条目到队尾；
   - 包级写函数 `removePauseHandoff(l *PauseHandoffLedger, key PauseHandoffKey)`：删除目标条目并重建 `byKey` 索引，**保持剩余 `Entries` 严格 FIFO 顺序**；
   - 包级写函数 `resetPauseHandoff(l *PauseHandoffLedger)`：置 `Entries = nil` 并 `clear(byKey)`。

### 步骤 3.3：`transitions.go` 5 个包级纯转移函数精确签名与逻辑

1. `func Init(st *State, req InitReq) (InitOutcome, InitResp)`：
   - 校验 `pid := strings.TrimSpace(req.ProcessID); pid != ""` 且 `req.MaxConcurrency > 0`（否则 `InitRejected` 不动原状态）；
   - 执行 `*st = NewState(pid, req.MaxConcurrency, req.LedgerLimit)`，置 `st.ProcessEpoch = 1`，返回 `InitApplied`。
2. `func BeginReserve(st *State, req BeginReserveReq) (ReserveOutcome, BeginReserveResp)`：
   - ① 若 `strings.TrimSpace(req.TaskID) == ""` -> `ReserveInvalidInput`；
   - ② **零值防绕过围栏**：若 `req.ProcessID == "" || st.ProcessID == "" || req.ProcessID != st.ProcessID` -> `ReserveStaleProcess`（返回当前 `st.ProcessID`）；
   - ③ 去重检查：`attempt := AttemptIdentity{req.TaskID, req.Generation, req.Attempt}`；若 `st.Completed.Matches(st.ProcessID, req.LeaseID, attempt)` 或 `hasActiveDuplicate(st.Active, req)`（遍历 `st.Active` 匹配 `(req.LeaseID != "" && e.LeaseID == req.LeaseID) || (e.TaskID == req.TaskID && e.Generation == req.Generation && e.Attempt == req.Attempt)`）-> 返回 `ReserveDuplicate` + `Key: ActiveKey(req.LeaseID, attempt)` + `Duplicate: true`；
   - ④ 容量检查：若 `len(st.Active) >= st.MaxConcurrency` -> `ReserveCapacityFull`；
   - ⑤ 执行器检查：若 `!req.ExecutorSupported` -> `ReserveUnsupportedExecutor`；
   - ⑥ 写入 `st.Active[key] = ActiveEntry{Key: key, ProcessID: st.ProcessID, ..., Phase: PhaseReserving}`（先 `if st.Active == nil { st.Active = make(...) }` 防 nil map panic）-> 返回 `ReserveAccepted`。
3. `func CommitLaunch(st *State, req CommitLaunchReq) (CommitOutcome, CommitLaunchResp)`：
   - ① 若 `req.ProcessID == "" || st.ProcessID == "" || req.ProcessID != st.ProcessID` -> `CommitFenced`（绝不触碰新进程 `st.Active`！）；
   - ② 查 `entry, ok := st.Active[req.Key]`；若 `!ok || entry.ProcessID != st.ProcessID` -> `CommitFenced`；
   - ③ 若 `entry.Phase != PhaseReserving` -> `CommitMissing`；
   - ④ 若 `entry.Aborted`：
     - `delete(st.Active, req.Key)`；
     - `recordCompleted(&st.Completed, st.ProcessID, entry.LeaseID, AttemptIdentity{entry.TaskID, entry.Generation, entry.Attempt})`（防延迟重试再启动）；
     - **B2 暂停并发闭环**：若 `entry.PauseEpoch > 0`，同步调用 `recordPauseHandoff(&st.PauseHandoffs, pauseKeyForEntry(entry), PauseHandoffResult{Accepted: false, HTTPStatus: HTTPStatusConflict, Reason: "pause checkpoint handoff was interrupted by abort"})`（确保等待 `handle.done` 的并发 `handlePauseTask` 精确返回 `409` 而非 `504`！）；
     - 返回 `CommitAborted`；
   - ⑤ 正常晋升：`entry.Phase = PhaseRunning`，写回 `st.Active[req.Key] = entry`，调用 `removePauseHandoff(&st.PauseHandoffs, pauseKeyForEntry(entry))`，返回 `CommitAccepted` + `AlreadyPaused: entry.Paused, PauseEpoch: entry.PauseEpoch`。
4. `func RollbackReserve(st *State, req RollbackReserveReq) (RollbackOutcome, RollbackReserveResp)`：
   - 仅当 `req.ProcessID != "" && st.ProcessID != "" && req.ProcessID == st.ProcessID` 且 `entry, ok := st.Active[req.Key]` 满足 `entry.ProcessID == st.ProcessID && entry.Phase == PhaseReserving` 时执行 `delete(st.Active, req.Key)`（**绝不写入 `Completed`**）返回 `RollbackReleased`；否则返回 `RollbackIgnored`。
5. `func SelfFenceRotate(st *State, req SelfFenceRotateReq) (RotateOutcome, SelfFenceRotateResp)`：
   - 校验 `newID := strings.TrimSpace(req.NewProcessID); newID != "" && newID != st.ProcessID`（否则 `RotateRejected`）；
   - 用 `slices.Sorted(maps.Keys(st.Active))` 按确定性字典序收集 `fencedKeys`；清空 `st.Active`；调用 `resetCompleted(&st.Completed)` 与 `resetPauseHandoff(&st.PauseHandoffs)`；推进 `oldID := st.ProcessID; st.ProcessID = newID; st.ProcessEpoch++` -> 返回 `RotateApplied`。

### 步骤 3.4：`control.go` 6 个包级纯转移函数精确签名与逻辑

1. **确定性合取匹配辅助 `matchControlActive(st *State, req ControlReq) (ActiveEntry, bool)`**（对齐 `nib/worker/handlers.go:401-420`）：
   - 按 `for _, key := range slices.Sorted(maps.Keys(st.Active))` 确定性遍历；
   - 严格 **AND 合取过滤**：`entry.TaskID == req.TaskID && entry.Generation == req.Generation && (req.LeaseID == "" || entry.LeaseID == req.LeaseID) && (req.Attempt == 0 || entry.Attempt == req.Attempt)`；返回首个命中项。
2. `func CheckPing(st *State, req CheckPingReq) (ControlOutcome, CheckPingResp)`：
   - 若 `st.ProcessID == "" || (req.ProcessID != "" && req.ProcessID != st.ProcessID)` -> `ControlStaleProcess`；否则 `ControlMatched` + `ActiveCount: len(st.Active)`。
3. `func RequestAbort(st *State, req ControlReq) (ControlOutcome, ControlResp)`：
   - 若 `st.ProcessID == "" || (req.ProcessID != "" && req.ProcessID != st.ProcessID)` -> `ControlStaleProcess`；
   - 调 `matchControlActive`：未命中 -> `ControlNotFound`；命中 -> 设 `entry.Aborted = true` 写回 `st.Active[entry.Key]` -> `ControlMatched` + `MatchedKey`。
4. `func RequestPause(st *State, req ControlReq) (ControlOutcome, ControlResp)`：
   - ① 若 `st.ProcessID == "" || (req.ProcessID != "" && req.ProcessID != st.ProcessID)` -> `ControlStaleProcess`；
   - ② **先查活跃再查留存（防旧 502 遮蔽 `PhaseReserving` 重试！）**：调 `matchControlActive(st, req)`：
     - 命中：若 `!entry.Paused` 置 `entry.Paused = true, entry.PauseEpoch++, entry.PauseAccepted = false, entry.PauseErrReason = "", entry.PauseErrTimedOut = false` 并写回 `st.Active[entry.Key]`（已 `Paused` 则幂等保持原 `PauseEpoch`）；返回 `ControlMatched` + `MatchedKey` + `Phase` + `PauseEpoch`；
     - 未命中：查 `st.PauseHandoffs.Lookup(pauseKeyForControl(req, st.ProcessID))`；命中返回 `ControlRetained` + `Retained: &res`，未命中返回 `ControlNotFound`。
5. `func RecordPauseCheckpoint(st *State, req RecordPauseCheckpointReq) (CheckpointOutcome, RecordPauseCheckpointResp)`：
   - 校验 `st.ProcessID != "" && req.ProcessID == st.ProcessID && req.PauseEpoch > 0`，查 `entry, ok := st.Active[req.Key]` 且 `entry.ProcessID == st.ProcessID && entry.PauseEpoch == req.PauseEpoch && entry.Paused && !entry.Aborted`；
   - 不满足返回 `CheckpointIgnored`；若 `!req.Accepted && entry.PauseAccepted` 直接返回 `CheckpointIgnored`（已确认暂停绝不被晚到失败覆写）；否则 `req.Accepted` 时置 `entry.PauseAccepted = true, entry.PauseErrReason = "", entry.PauseErrTimedOut = false`，`!req.Accepted` 时写入 `entry.PauseErrReason = req.ErrReason, entry.PauseErrTimedOut = req.TimedOut`，写回并返回 `CheckpointRecorded`。
6. `func CheckDecisionTarget(st *State, req DecisionTargetReq) (ControlOutcome, DecisionTargetResp)`（对齐 `nib/worker/execute.go:554-611`）：
   - ① 若 `strings.TrimSpace(req.TaskID) == ""` -> `ControlNotFound`；
   - ② 若 `st.ProcessID == "" || (req.ProcessID != "" && req.ProcessID != st.ProcessID)` -> `ControlStaleProcess`；
   - ③ 按 `slices.Sorted(maps.Keys(st.Active))` 确定性遍历，**跳过 `entry.Phase != PhaseRunning`**，按 `entry.TaskID == req.TaskID && (req.Generation == 0 || entry.Generation == req.Generation) && (req.Attempt == 0 || entry.Attempt == req.Attempt) && (req.LeaseID == "" || entry.LeaseID == req.LeaseID)` 筛选；
   - ④ `0` 命中 -> `ControlNotFound`；`> 1` 命中 -> `ControlAmbiguous`；唯一命中 -> `ControlMatched` + `MatchedKey`。
7. `func SettleActive(st *State, req SettleActiveReq) (SettleOutcome, SettleActiveResp)`（对齐 `nib/worker/execute.go:363-377, 409-435` 与 `pause_handoff.go:172`）：
   - ① 若 `st.ProcessID == "" || req.ProcessID != st.ProcessID` -> `SettleFenced`（双键退场围栏，绝不误删新进程同名 key！）；
   - ② 查 `entry, ok := st.Active[req.Key]`；若 `!ok || entry.ProcessID != st.ProcessID` -> `SettleNotFound`；
   - ③ `delete(st.Active, req.Key)`；
   - ④ 若 `req.MarkFenced` -> 返回 `SettleFenced`（不写 `PauseHandoffs`、不写 `Completed`）；
   - ⑤ 结算 `PauseHandoffs`（仅当 `entry.PauseEpoch > 0`）：
     - `entry.Aborted` -> `res = PauseHandoffResult{Accepted: false, HTTPStatus: HTTPStatusConflict, Reason: "pause checkpoint handoff was interrupted by abort"}`；
     - `entry.PauseAccepted` -> `res = PauseHandoffResult{Accepted: true, HTTPStatus: HTTPStatusOK}`；
     - 否则 -> `status := HTTPStatusBadGateway; if entry.PauseErrTimedOut { status = HTTPStatusTimeout }`，`reason := entry.PauseErrReason; if reason == "" { reason = "pause checkpoint was not accepted by the task actor" }`，`res = PauseHandoffResult{Accepted: false, HTTPStatus: status, Reason: reason}`，同时置 `suppress = true`；
     - 规范化 `res.HTTPStatus = res.NormalizedStatus(); res.Reason = res.NormalizedReason()`，调 `recordPauseHandoff(&st.PauseHandoffs, pauseKeyForEntry(entry), res)`；
   - ⑥ 合并 `suppress = suppress || req.SuppressCompletion`：若 `!suppress` 调 `recordCompleted(&st.Completed, st.ProcessID, entry.LeaseID, AttemptIdentity{entry.TaskID, entry.Generation, entry.Attempt})` 返回 `SettleCompleted`，否则返回 `SettleSuppressed`。

### 步骤 3.5：更新 `nib` 依赖快照

```powershell
go test ./tests/arch -run TestNibDependencyGraphSnapshot -update
go test ./tests/arch/... -count=1
```

---

## 4. 绵密四维测试用例设计（`nib/worker/gen/workerstate/domain/domain_test.go`，全部 22 条必写）

#### A. 主流程（Happy Path）
1. **`TestDomain_ReserveCommitSettleHappyPath`**：`Init("p1", 2, 0)` -> `BeginReserve(l1)`（`PhaseReserving`）-> `CommitLaunch(l1)`（`PhaseRunning`）-> `SettleActive(l1)`（`SettleCompleted`）-> 验证槽位释放、`Active` 清空、`Completed` 记入 `l1`，重放 `BeginReserve(l1)` 返回 `ReserveDuplicate`。
2. **`TestDomain_PauseCheckpointAndRetainedHandoffHappyPath`**：`BeginReserve` -> `CommitLaunch` -> `RequestPause`（`PauseEpoch=1`）-> `RecordPauseCheckpoint(epoch=1, accepted=true)` -> `SettleActive` -> 验证写入 `PauseHandoffs`（`Accepted=true, HTTPStatus=200`）且后续重放 `RequestPause` 返回 `ControlRetained`（`200`）。
3. **`TestDomain_SelfFenceRotateIsolatesOldAndNewProcess`**：`p1` 持有 `l1`（`PhaseRunning`）与 `l2`（`PhaseReserving`）且 `Completed` 含 `l0` -> `SelfFenceRotate("p2")` -> 断言返回排序后的 `FencedKeys`、`Active`/`Completed`/`PauseHandoffs` 全部清空、`ProcessEpoch` 递增、`p2` 立即恢复满额容量并可接受新 `l0`。
4. **`TestDomain_CommitLaunchClearsStalePauseHandoffForSameKey`**：某 key 暂停失败走 `SettleSuppressed`（留存 `502` 于 `PauseHandoffs`），重试 `BeginReserve` -> `CommitLaunch` -> 断言旧 `PauseHandoffs` 已清除。

#### B. 典型错误流程（Typical Error Flows）
5. **`TestDomain_BeginReserveErrors_StaleCapacityUnsupportedInvalid`**：表驱动覆盖空 `TaskID`（`ReserveInvalidInput`）、错误 `ProcessID`（`ReserveStaleProcess`）、满容（`ReserveCapacityFull`）、`ExecutorSupported=false`（`ReserveUnsupportedExecutor`），状态零突变。
6. **`TestDomain_RollbackReserveFreesSlotWithoutPoisoningCompleted`**：`BeginReserve(l1)`（满容 1）-> `RollbackReserve(l1)` -> 断言 `Active` 归零且 `Completed` **未**记录 `l1` -> 重试 `BeginReserve(l1)` 成功返回 `ReserveAccepted`。
7. **`TestDomain_PauseWithoutAcceptedCheckpointSuppressesCompletionAndRetainsFailure`**：`RequestPause` -> 子用例 (a) 未传错误 `SettleActive` 留存 `502` 且默认原因精确为 `"pause checkpoint was not accepted by the task actor"`；子用例 (b) `RecordPauseCheckpoint(accepted=false, timedOut=true)` -> `SettleActive` 留存 `504` 并返回 `SettleSuppressed`（不入 `Completed`）。
8. **`TestDomain_InitAndRotateRejectEmptyOrSameProcessID`**：`Init("", 1, 0)`、`Init("p1", 0, 0)`、`SelfFenceRotate("")`、`SelfFenceRotate("p1")` 全部返回 `Rejected` 且不破坏现存状态。

#### C. 对抗性边缘情况（Adversarial Edge Cases）
9. **`TestDomain_ConcurrentDuplicateDuringReservingPhase`**：`BeginReserve(l1)` 处于 `PhaseReserving` -> 相同 `LeaseID` 或不同 `LeaseID` 但相同 `(TaskID, Gen, Attempt)` 再次 `BeginReserve` -> 命中 `ReserveDuplicate` 且绝不占第二槽位。
10. **`TestDomain_SelfFenceDuringReservingBlocksCommitAndRollback`**：`BeginReserve(l1, "p1")` -> `SelfFenceRotate("p2")` -> `p2` 预留同名 `l1` -> `CommitLaunch(l1, "p1")` 返回 `CommitFenced`、`RollbackReserve(l1, "p1")` 返回 `RollbackIgnored`，`p2` 的 `l1` 毫发无损！
11. **`TestDomain_AbortDuringReservingRecordsCompletedAndRetains409ForPaused`**：
    - 子用例 (a)：`BeginReserve(l1)` -> `RequestAbort(l1)` -> `CommitLaunch(l1)` -> 返回 `CommitAborted`，`Active` 释放且 `l1` 写入 `Completed`；
    - 子用例 (b)（B2 闭环）：`BeginReserve(l1)` -> `RequestPause(l1)`（`PauseEpoch=1`）-> `RequestAbort(l1)` -> `CommitLaunch(l1)` -> 断言返回 `CommitAborted` 且 `PauseHandoffs` 写入 `409 Conflict ("pause checkpoint handoff was interrupted by abort")`，随后 `RequestPause` 命中 `ControlRetained(409)`！
12. **`TestDomain_PauseDuringReservingPrioritizedOverStaleHandoffAndSurvivesCommit`**：
    - 某 key 留存过期 `502` 于 `PauseHandoffs` -> 重试 `BeginReserve` 进入 `PhaseReserving` -> 此时发 `RequestPause` -> 断言**优先命中活跃预留项返回 `ControlMatched`**（不被旧 `502` 遮蔽！）-> 再调用 `CommitLaunch` -> 返回 `CommitAccepted` 且 `AlreadyPaused == true, PauseEpoch == 1`！
13. **`TestDomain_LateP1SettleCannotDeleteP2SameActiveKey`**：`p1` 跑 `l1` -> `SelfFenceRotate("p2")` -> `p2` 启动同名 `l1` -> 迟到 `SettleActive(ProcessID:"p1", Key:key)` -> 返回 `SettleFenced`，`p2` 的活跃项毫发无损。
14. **`TestDomain_CompletedLedgerRingBufferEvictionAndPauseLedgerStrictFIFOAfterRemove`**：
    - 子用例 (a)：`CompletedLedger(Limit=2)` 连续写 5 条，验证淘汰最老项且 `byLease`/`byAttempt` 下标不串槽；
    - 子用例 (b)（B5 闭环）：`PauseHandoffLedger(Limit=3)` 插入 `K1, K2, K3, K4`（淘汰 `K1` 剩 `[K2, K3, K4]`）-> `removePauseHandoff(K3)` 剩 `[K2, K4]` -> 插入 `K5, K6` -> 断言淘汰最老的 `K2` 而保留 `[K4, K5, K6]`（严格 FIFO，绝不误删 `K4`！）。
15. **`TestDomain_MatchControlActiveConjunctiveAndDeterministic`**：并发容量 `2` 下同一 `(TaskID, Gen)` 运行 `a1` 与 `a2`：验证 `ControlReq{LeaseID: l1, TaskID: "wrong"}` 因严格 AND 合取返回 `ControlNotFound`；验证省略 `LeaseID`/`Attempt` 重复调用 100 次均确定性命中字典序最小 key；验证 `PauseHandoffLedger.Lookup` 逆序确定性命中最近记录。
16. **`TestDomain_EmptyLeaseIDConcurrentAttemptsNeverCollideInActiveMap`**：并发容量 `2` 下同时 `BeginReserve` `(LeaseID:"", TaskID:"t1", Gen:1, Attempt:1)` 与 `(LeaseID:"", TaskID:"t1", Gen:1, Attempt:2)` -> 断言两者 `ActiveKey` 互不相同、`len(st.Active) == 2` 无静默覆写！
17. **`TestDomain_RecordPauseCheckpointRejectsStaleEpochAndAborted`**：`PauseEpoch=1` 时提交 `epoch=0`/`2`、已 `Aborted`、或 `PauseAccepted=true` 后再传失败 -> 全部返回 `CheckpointIgnored`，已确认暂停不被覆写。
18. **`TestDomain_StateCloneDeepCopyAndJSONMarshalWithTLACompat`**：对含活跃项与双账本的 `State` 执行 `cp := st.Clone()`，验证修改 `cp` 零污染原 `st`；并执行 **`json.Marshal(st)` 断言返回 `err == nil`**（确保 `-tags with_tla` 追踪序列化绝不静默失败！）。

#### D. 安全与隔离场景（Security & Isolation）
19. **`TestDomain_ZeroValueUninitializedStateFailsClosed`**：对零值 `var st State`（未调 `Init`，`ProcessID == ""`）调用 `BeginReserve(ProcessID:"")`、`CheckPing(ProcessID:"")`、`RequestAbort(ProcessID:"")`、`RequestPause(ProcessID:"")`、`CheckDecisionTarget(ProcessID:"")`、`SettleActive(ProcessID:"")` -> 断言全部 fail-closed 拒绝（`ReserveStaleProcess` / `ControlStaleProcess` / `SettleFenced`）且零 nil-map panic！
20. **`TestDomain_StaleOrEmptyProcessIDNeverBypassesStartOrControl`**：已初始化 `p1` 下，`BeginReserve` 传 `""` 与 `"p-old"` 均返 `ReserveStaleProcess`；`RequestAbort`/`RequestPause`/`CheckDecisionTarget`/`CheckPing` 传 `"p-old"` 均返 `ControlStaleProcess` 且零状态泄露。
21. **`TestDomain_CheckDecisionTargetBlocksEmptyTaskIDReservingAndAmbiguousRouting`**：
    - 空 `TaskID` -> `ControlNotFound`；
    - 目标处于 `PhaseReserving` -> `ControlNotFound`（绝不提前投递人机决策！）；
    - 同 `TaskID` 两个 `PhaseRunning` attempt 省略 `LeaseID`/`Generation`/`Attempt` -> 返回 **`ControlAmbiguous`**；带上精确 `LeaseID` 或 `(Generation, Attempt)` 精准路由。
22. **`TestDomain_CrossProcessSameLeaseIDCannotCrossPolluteCompletedOrPauseHandoffs`**：`p1` 留存 `l1` 于 `Completed` 与 `PauseHandoffs` -> `SelfFenceRotate("p2")` -> 验证 `p2` 不受 `p1` 账本任何影响，且迟到 `p1` 的 `RecordPauseCheckpoint` / `SettleActive` 绝不能写入 `p2` 的双账本。

---

## 5. 验收门禁清单（全部全绿方可提交本片）

1. `go run ./cmd/hookspurity ./nib/worker/... ./nib/...` 全绿（零 `HP001`–`HP005` 违规）；
2. `go run ./cmd/nibboundary ./nib/...` 全绿（零 `[NIB001]`/`[NIB002]` 违规）；
3. `go test -race -count=1 ./nib/worker/gen/workerstate/domain/...` 全部 22 条用例全绿；
4. `go test -count=1 ./tests/arch/...` 全绿（含已更新的 `nib_dependency_snapshot.json`）；
5. `go run ./scripts/check-go-quality.go` 全绿（所有函数满足 `funlen <= 80`、`gocognit <= 30`）。
