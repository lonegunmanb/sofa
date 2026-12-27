# 分片 290b：Namespace 串行 `DependencyGateActor`、Kahn 环检测与 TLA+ 形式化证明

> **上位规范**：执行本分片前必须完整通读 [nib-universal-platform-design.md](./nib-universal-platform-design.md)（§4.2）与前置分片 [290a-task-actor-waiting-deps-tla.md](./290a-task-actor-waiting-deps-tla.md)。
> **所属阶段**：Stage 17 Track C（批量提交与依赖门控第 2 片：新建独立 `DependencyGateActor` 纯领域/Actor 包与 `nib/contracts/depgate` TLA+ 协议规约，零触碰 `nib/server` 或 `TaskActor`）
> **前置依赖**：`290a`。
> **工作量预算**：`C=3, B=1 (纯新建 nib/actor/depgate + nib/contracts/depgate，零改动既有 Actor/Server), L=1 (存量修改 0 行，全新代码 ≈ 880 LOC), S=3 (Kahn 环检测与反向初等环提取、DepOnReady 一次性锁存与未就绪终结、级联传播含 DepOnCompleted 放行与有界修剪), G=2 (scripts/verify-tla.sh --update-lock 与负控测试) => SWU=10`（上限 `<=12`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. **定义 `DependencyGateActor` 线协议 DTO（`nib/actor/depgate/types.go`）**：
     - 常量 `ActorType = "DependencyGateActor"`（Actor ID 即 `namespace`，借助 Dapr 单线程 Turn 锁串行化同 Namespace 全部跨批环检测与反向依赖边登记，彻底杜绝并发双批 `B->A` 与 `A->B` 交叉成环）；
     - 冻结请求/响应结构（支持 `KnownUpstreams` 接纳经单任务 `POST /api/v1/tasks` 提交或已修剪的同 Namespace 既有上游）：
       ```go
       const (
           MaxBatchTasks            = 256
           MaxRetainedTerminalNodes = 4096
           TerminalRetentionTTL     = 24 * time.Hour
           ErrorCodeCycle           = "DEPENDENCY_CYCLE"
           ErrorCodeUnknownDep      = "UNKNOWN_DEPENDENCY"
           ErrorCodeInvalidInput    = "INVALID_ARGUMENT"
           ActionKindRelease        = "release"
           ActionKindFail           = "fail"
       )

       type BatchTaskNode struct {
           TaskID     string                 `json:"task_id"`
           Generation uint64                 `json:"generation"`
           DependsOn  []model.TaskDependency `json:"depends_on,omitempty"`
       }

       type UpstreamSnapshot struct {
           TaskID     string           `json:"task_id"`
           Generation uint64           `json:"generation"`
           Status     model.TaskStatus `json:"status"`
           Ready      bool             `json:"ready"`
           Reason     string           `json:"reason,omitempty"`
       }

       type RegisterBatchReq struct {
           Namespace      string             `json:"namespace"`
           Tasks          []BatchTaskNode    `json:"tasks"`
           KnownUpstreams []UpstreamSnapshot `json:"known_upstreams,omitempty"` // 控制面核验的同 NS 存量外部根任务
           RegisteredAt   time.Time          `json:"registered_at"`
       }

       type RegisterBatchResp struct {
           Accepted        bool     `json:"accepted"`
           ErrorCode       string   `json:"error_code,omitempty"`
           CyclePath       []string `json:"cycle_path,omitempty"` // 执行顺序初等环 [A, B, ..., A]
           UnknownTaskID   string   `json:"unknown_task_id,omitempty"`
           Reason          string   `json:"reason,omitempty"`
           EdgesRegistered int      `json:"edges_registered,omitempty"`
           UpstreamToProbe []string `json:"upstream_to_probe,omitempty"` // 初次与幂等重放均返回，供控制面 Subscribe-Before-Snapshot 核验
       }

       type EvaluateUpstreamReq struct {
           Namespace  string             `json:"namespace"`
           Snapshots  []UpstreamSnapshot `json:"snapshots"`
           ObservedAt time.Time          `json:"observed_at"`
       }

       type GateAction struct {
           Kind             string                      `json:"kind"` // "release" | "fail"
           DownstreamTaskID string                      `json:"downstream_task_id"`
           Generation       uint64                      `json:"generation"`
           Policy           model.UpstreamFailurePolicy `json:"policy,omitempty"`
           Reason           string                      `json:"reason,omitempty"`
       }

       type EvaluateUpstreamResp struct {
           Accepted bool         `json:"accepted"`
           Actions  []GateAction `json:"actions,omitempty"`
       }
       ```
  2. **实现纯领域状态机与运行时全图不变量校验（`nib/actor/depgate/domain/`，严格满足 `hookspurity` `[HP001]`–`[HP005]`）**：
     - **`state.go`（遵守 `[HP005]` 零指针接收者方法）**：
       - `State{Namespace string, Nodes map[string]*NodeRecord, ReverseEdges map[string][]string}`，`NodeRecord{TaskID, Generation, Status, Ready, EverReady bool, GateState string ("root"|"waiting"|"released"|"failed"), Deps []DepEdge, UpdatedAt time.Time}`，`DepEdge{UpstreamTaskID, Condition, OnUpstreamFail, Satisfied bool}`；
       - 仅在值接收者上实现 **`func (s State) Clone() State`**（严禁在 `State`/`NodeRecord` 上定义指针接收者方法以免触发 `[HP005]`，与 `nib/actor/task/domain/state.go:116` 完全一致）；
       - 实现 **`CheckInvariants(st State) error`**：在每次生产提交前遍历真实 `st.Nodes` 全量校验 4 条核心安全不变量（无过早放行、已锁存/已放行单调不可逆、`ReverseEdges` 双向一致性、终态非回退）；
     - **`register.go`（`RegisterBatch(st *State, req *RegisterBatchReq, now time.Time)` — Kahn 环检测与零动作 Subscribe-Before-Snapshot 登记）**：
       - 严格对齐 `290a` 校验：`Namespace` 非空无前后空白、`1 <= len(Tasks) <= MaxBatchTasks`、批内 `TaskID` 非空无前后空白且无重名、每项 `len(DependsOn) <= 64`、无自依赖/无重边、合法 `Condition` 与 `EffectiveOnUpstreamFail()`；
       - **安全播种 `KnownUpstreams`**：对 `req.KnownUpstreams` 中的每个外部已知上游，若尚不在 `st.Nodes` 则安全播种为 `GateState = "root"`（零入边、绝不成环，按 `snap.Ready && !snap.Status.IsTerminal()` 初始化 `EverReady`）；若已在 `st.Nodes` 则校验 `Generation` 一致且绝不覆盖其 `Deps`/`GateState`、绝不降级 `EverReady` 或已落盘终态；
       - 核验全部 `dep.TaskID` 均存在于本批或更新后的 `st.Nodes`（缺失返 `ErrorCodeUnknownDep` + `UnknownTaskID`，**零状态变更**）；
       - **幂等重放**：已以相同 `(TaskID, Generation, DependsOn)` 存在的节点幂等跳过（冲突返 `ErrorCodeInvalidInput`）；
       - **确定性 Kahn 环检测与初等环提取**：在联合图上按字典序队列执行 Kahn 排序；若存在入度非零剩余节点，从字典序最小剩余节点出发**沿剩余节点间的反向 `DependsOn` 边回溯**（每步选字典序最小剩余前驱，避免坠入环外下游死胡同 `C`）提取严格初等环，反转为执行顺序 `[A, B, ..., A]` 返回 `ErrorCodeCycle` 且**零状态变更**；
       - **Subscribe-Before-Snapshot 铁律**：`RegisterBatch` **绝不直接返回 `GateAction`**（避免在控制面尚未向 `TaskActor.SubmitTask` 创建下游前提前派发 `DependenciesSatisfied`），但在**首次登记与幂等重放时均返回去重排序的 `UpstreamToProbe`**；
     - **`evaluate.go`（`EvaluateUpstream(st *State, req *EvaluateUpstreamReq, now time.Time)` — 吸收终态、外部取消处理、三条件求值与确定性有界修剪）**：
       - **终态吸收与严格 `EverReady` 锁存**：对 `req.Snapshots` 中匹配 `(TaskID, Generation)` 的节点，若当前 `node.Status.IsTerminal()` 则保持原终态不可逆（忽略迟到非终态或冲突终态快照）；仅当 `snap.Ready && !snap.Status.IsTerminal()` 时单调置 `node.EverReady = true`（对齐 `289a` `Inv_ReadyOnlyWhileRunning`）；
       - **绝不因快照未变化而跳过下游评估**：对 `req.Snapshots` 中每个匹配上游，即便 `(Status, Ready)` 与 `st.Nodes` 现存值一致，也**必须**将其加入本轮 BFS 评估队列（保证 Subscribe-Before-Snapshot 对已 `SUCCEEDED`/`EverReady` 上游零漏唤醒）；
       - **直接外部取消/终结的 `waiting` 节点**：若 `EvaluateUpstream` 收到某 `GateState == "waiting"` 节点的终态快照（如用户直调 `TaskActor.CancelTask`），直接收敛其 `GateState`（`FAILED`/`CANCELED` → `"failed"`；`SUCCEEDED` → `"released"`）且**不对自身发动作**，立即将其入队 BFS 传播给其下游；
       - **三条件求值与单 Turn 级联传播**：
         - `DepOnSucceeded`：`SUCCEEDED` 满足；`FAILED`/`CANCELED` 触发 `OnUpstreamFail`；
         - `DepOnReady`：`up.Ready || up.EverReady` 永久锁存满足；`!dep.Satisfied && up.Status.IsTerminal()` 触发 `OnUpstreamFail`；
         - `DepOnCompleted`：`up.Status.IsTerminal()`（含因级联失败投影为 `CANCELED`/`FAILED` 的节点！）一律满足并**触发 `ActionKindRelease`**；
         - 全满足 → `GateState = "released"` + `GateAction{Kind: "release"}`；任一失败 → `GateState = "failed"` + 投影终态（`cancel -> CANCELED` / `fail -> FAILED`）+ `GateAction{Kind: "fail"}` 并入队 BFS 确定性字典序级联下游；已 `released`/`failed` 节点绝不回退；
       - **确定性有界修剪（防单键信封无限膨胀）**：Turn 末按显式 `now` 对同时满足 `Status.IsTerminal() && GateState != "waiting"` 且**无任何现存 `waiting` 节点依赖它**的历史节点，优先清理超过 `TerminalRetentionTTL (24h)` 者，若总量仍超 `MaxRetainedTerminalNodes (4096)` 则按 `(UpdatedAt, TaskID)` 升序确定性淘汰并同步清理 `ReverseEdges`（后续批次若再依赖已淘汰历史根，仍可通过 `KnownUpstreams` 安全重播）。
  3. **实现无循环依赖的 `DependencyGateActor`（`nib/actor/depgate/runtime/actor.go`）与 TLA-only 协议规约（`nib/contracts/depgate/dependency_gate_spec.go`）及 TLC 证明**：
     - **生产 Actor（`nib/actor/depgate/runtime/actor.go`，独立子包 `package runtime` 分别导入纯 DTO 包 `nib/actor/depgate` 与纯领域包 `nib/actor/depgate/domain`，零 Go 循环导入；采用与 `DispatcherRegistry`/`ClaimLifecycleGC` 同构的 TLA-only 协议模型 + `actorrt` 真实全图 `InvariantHook` 模式）**：
       - 基于 `actorrt.Runtime[struct{}, domain.State]` 托管单键 `PersistedEnvelope`、`turnMu` 串行与 `SaveAtomic` 原子提交，挂载 **`InvariantHook: func(_ struct{}, dom domain.State) error { return domain.CheckInvariants(dom) }`**，暴露 `RegisterBatch` 与 `EvaluateUpstream` 两个 Dapr Actor 方法（零 `time.Now()`，注入时钟）；
     - **TLA-only 形式化协议规约（`nib/contracts/depgate/dependency_gate_spec.go`，由 `scripts/verify-tla.sh` 自动发现并锁入 `proofs.lock.json`）**：
       - 声明 `//sofa:actor name=DependencyGate type=DependencyGateActor package=depgate domain_type=DepGateDomain`（不生成静态 4 节点 Go 文件），冻结完整带单调见证位的 `DepGateCtrl` 字段：
         - `Registered bool`
         - `U1Status string`（`{QUEUED,RUNNING,SUCCEEDED,FAILED,CANCELED}`）、`U1Ready bool`、`U1EverReady bool`、`U1Latched bool`、`U1EverLatched bool`
         - `U2Status string`（`{QUEUED,RUNNING,SUCCEEDED,FAILED,CANCELED}`）
         - `M1Gate string`（`{unregistered,waiting,released,failed}`）、`M1EverReleased bool`、`M1Status string`（`{WAITING_DEPS,QUEUED,SUCCEEDED,FAILED,CANCELED}`）
         - `D1Gate string`（`{unregistered,waiting,released,failed}`，固定边为 `d1 --(on_succeeded, cancel)--> m1`）
       - 动作覆盖：上游 `u1`/`u2` 在 `RegisterBatch` 之前或之后独立演进（`Ready`/`NotReady`/终结）、`RegisterBatch` 与 `EvaluateSnapshot`（Subscribe-Before-Snapshot）以及 `m1 -> d1` 级联传播；
       - 冻结 4 条严格单态安全不变量：
         1. `Inv_NoPrematureDispatch`: `actorspec.Implies(ctrl.M1Gate == "released", ctrl.Registered && ctrl.U1Latched && ctrl.U2Status == "SUCCEEDED")`
         2. `Inv_OnReadyLatchMonotonic`: `actorspec.Implies(ctrl.U1EverLatched, ctrl.U1Latched) && actorspec.Implies(ctrl.U1Latched, ctrl.U1EverReady) && actorspec.Implies(ctrl.M1EverReleased, ctrl.M1Gate == "released")`
         3. `Inv_FailurePropagationSound`: `actorspec.Implies(ctrl.U2Status == "FAILED" || ctrl.U2Status == "CANCELED", ctrl.M1Gate != "released") && actorspec.Implies(!ctrl.U1EverReady && (ctrl.U1Status == "SUCCEEDED" || ctrl.U1Status == "FAILED" || ctrl.U1Status == "CANCELED"), ctrl.M1Gate != "released")`
         4. `Inv_CascadeSound`: `actorspec.Implies(ctrl.D1Gate == "released", ctrl.M1Gate == "released" && ctrl.M1Status == "SUCCEEDED") && actorspec.Implies(ctrl.M1Gate == "failed" || ctrl.M1Status == "FAILED" || ctrl.M1Status == "CANCELED", ctrl.D1Gate != "released")`
     - 新增 `//go:build formal` 负控测试 `nib/specgen/depgate_formal_test.go`（`TestFormalDependencyGateNegativeControls`：1. 放行跳过 `U2Status == "SUCCEEDED"` 触发 `Inv_NoPrematureDispatch`；2. 上游 `NotReady` 清除 `U1Latched`/撤销 `M1Gate` 触发 `Inv_OnReadyLatchMonotonic`；3. 将 `!U1EverReady && u1 终结` 误判为满足 `DepOnReady` 触发 `Inv_FailurePropagationSound`），运行 `SOFA_TLC_MAX_HEAP=1536m SOFA_TLC_WORKERS=2 GOMEMLIMIT=3GiB bash ./scripts/verify-tla.sh --update-lock` 刷新 `proofs.lock.json`（确认 `DependencyGate <= 150,000`）。
- **严禁触碰的禁区**：
  - 严禁在本片修改 `TaskActor`、`Dispatcher`、`nib/server/` 或 `nib/client/`（留待紧邻分片 `290c`）；
  - 严禁在 `nib/actor/depgate/domain/` 使用指针接收者方法（`[HP005]`）、`time.Now()`（`[HP004]`）或非确定性 map 迭代顺序；
  - 严禁跳过 `scripts/verify-tla.sh --ci`。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Create | `nib/actor/depgate/types.go` | 冻结 `ActorType`、`RegisterBatchReq/Resp`（含 `KnownUpstreams`）、`EvaluateUpstreamReq/Resp` 与 `GateAction` DTO |
| Create | `nib/actor/depgate/domain/state.go` | 定义持久化图状态 `State`/`NodeRecord`/`DepEdge`、值接收者 `State.Clone()` 与全图 `CheckInvariants(State)` |
| Create | `nib/actor/depgate/domain/register.go` | 实现 `RegisterBatch`（`KnownUpstreams` 播种、幂等重放、确定性 Kahn 环检测与反向初等环提取） |
| Create | `nib/actor/depgate/domain/evaluate.go` | 实现 `EvaluateUpstream`（吸收终态、外部取消收敛、三条件求值含 `DepOnCompleted` 级联放行与有界修剪） |
| Create | `nib/actor/depgate/domain/depgate_test.go` | 覆盖跨批成环/初等环、未知依赖/`KnownUpstreams`、幂等重放、三条件矩阵、外部取消与有界修剪单测 |
| Create | `nib/actor/depgate/runtime/actor.go` | 在独立子包基于 `actorrt.Runtime[struct{}, domain.State]` 与 `domain.CheckInvariants` 实现生产 `DependencyGateActor`（无包循环依赖） |
| Create | `nib/actor/depgate/runtime/actor_test.go` | 覆盖 `DependencyGateActor` 单键信封持久化重启恢复与并发 Turn 串行防环测试 |
| Create | `nib/contracts/depgate/dependency_gate_spec.go` | 冻结 `DependencyGate` TLA-only 协议规约、带单调见证位的 `DepGateCtrl` 与 4 条单态安全不变量 |
| Create | `nib/specgen/depgate_formal_test.go` | `//go:build formal` `TestFormalDependencyGateNegativeControls` 3 条 TLC 负控测试 |
| Modify | `verification/tla/generated/proofs.lock.json` | 随生成 `DependencyGate.{tla,cfg}` 由 `scripts/verify-tla.sh --update-lock` 同步刷新 |

---

## 3. 实施要点与验收门禁

1. **确定性、纯度与形式化门禁铁律**：所有新增生产函数严格满足 `funlen <= 80`、`gocognit <= 30` 且通过 `hookspurity`（值接收者 `State.Clone()`、显式 `now time.Time`）；Kahn 环检测、反向初等环提取、BFS 级联传播与有界修剪均严禁依赖 Go map 随机迭代；`DependencyGate` TLC 状态数严格 `<= 150,000`。
2. **验收命令**：
   - `go test -race ./nib/actor/depgate/...`
   - `go run ./cmd/hookspurity ./nib/actor/depgate/domain/...`
   - `SOFA_TLC_MAX_HEAP=1536m SOFA_TLC_WORKERS=2 GOMEMLIMIT=3GiB bash ./scripts/verify-tla.sh --ci`
   - `go test -tags=formal -run TestFormalDependencyGateNegativeControls ./nib/specgen/...`
   - `go run ./cmd/nibboundary ./nib/...`
   - `go run ./scripts/check-go-quality.go`
