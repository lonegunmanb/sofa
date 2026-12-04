# 分片 076a：Actor 有向图拓扑导出、单次读取状态缓存与 `ListDecisions` 剪枝止血

## 1. 目标与边界

本分片作为无极缩放 DAG 画布（`076`–`079b`）的后端控制面前置底座，一次性解决 **DAG 静态/动态有向边字段缺失** 与 **控制面 Actor 读取路径三大性能瓶颈**：

1. **导出完整 DAG 拓扑连接与宿主 `trap` 决策卡（`internal/actor/run`）**：
   - 在 `nodeStateRecord` 与 `NodeRunSummary` 中补齐持久化与序列化字段 `DependsOn []string`（`json:"depends_on,omitempty"`）与 `ParentDynamicAddr string`（`json:"parent_dynamic_addr,omitempty"`）；
   - 在 `seedPlanNodesRecursive` / `ensureNodeRecord` 中将模块内可见 DAG 节点依赖（`worker`、`dynamic_worker`、`serialized_worker`、`merge`、`module`、`preserve`）解析为规范地址写入 `DependsOn`；子模块（`modulePrefix != ""`）内无模块内上游的根节点自动连自父 `modulePrefix`；`serialized_worker` 展开的第 `0` 片连自父节点，第 `i > 0` 片连自前序切片 `inst[i-1]`；
   - 在 `GetRunStateResp` 中导出 `TrapDecisions []node.DecisionCard`（`json:"trap_decisions,omitempty"`），使单次 `GetRunState` 即可拿到 `merge` 等无独立 `NodeActor` 宿主的挂起决策卡。
2. **`daprhost.NewActorStateManager` 消除全仓 Actor 冷加载 `Contains + Get` 双倍读取与双倍解密（`internal/daprhost`）**：
   - `dapr/go-sdk@v1.16.0` 原生 `stateManagerCtx.Contains` 会完整调用 `GetActorState`（读取 SQLite 并执行 AES-256-GCM 解密）却直接丢弃字节不写缓存，导致紧随其后的 `sm.Get` 对同一键发起第二次 `GetActorState`（且原生 `Get` 在键不存在报错时还会把零值误写入 `stateChangeTracker`）；
   - 在 `internal/daprhost/state_manager.go` 实现面向 `daprclient.Client` 的单次读取缓存 `actor.StateManagerContext`，由 `daprhost.NewActorStateManager` 统一返回：**零侵入覆盖全仓所有 6 类 Actor**，使每次冷加载状态仅执行 **1 次** `GetActorState` RPC。
3. **`RunActor.ListDecisions` 状态剪枝 + 受限并发扇出，以及内存快照免阻塞读取（`internal/actor/run`）**：
   - `ListDecisionsReq` 新增可选过滤字段 `Status node.DecisionCardStatus`（`json:"status,omitempty"`）；当 `req.Status == node.DecisionCardPending` 时，`RunActor.ListDecisions` **仅查询 `rec.Status == node.StatusWaitingHuman || rec.Status == node.StatusPaused` 的 `worker` 节点**（彻底跳过 `PENDING`、`RUNNING`、`SUCCEEDED`、`FAILED` 节点），并使用受限并发（上限 `8`）替代串行循环；
   - `RunActor` 维护原子只读快照指针 `lastSnapshot atomic.Pointer[persistedRunState]`（在首次 `loadStateLocked` 命中及每次 `saveStateLocked` 成功后发布深拷贝快照），使只读的 `GetRunState` 在已有内存快照时**无需争抢 `Reconcile` / `git ls-remote` 持有的 `a.mu` 互斥锁**即可极速返回。

**前置依赖**：Stage 5（`055`）。

---

## 2. 涉及包与文件清单（严格限定 4 个核心实现文件 + 单测）

- `internal/daprhost/state_manager.go`（新增）& `internal/daprhost/manager.go`（更新 `NewActorStateManager`）
- `internal/daprhost/components_test.go`（或 `state_manager_test.go` 新增单测）
- `internal/actor/run/types.go`
- `internal/actor/run/run_actor.go`
- `internal/actor/run/run_test.go`（新增拓扑导出、状态剪枝与快照读取单测）

> **严禁越界修改**：本分片不修改 `internal/server` 或 `web/` 前端代码（HTTP/WS 层优化在 `076b` 独立交付）。

---

## 3. 保姆级实现细则与防坑约束

### 3.1 `internal/daprhost/state_manager.go` 缓存语义与事务安全红线

1. 实现完整的 `actor.StateManagerContext` 接口（`Add`、`Get`、`Set`、`SetWithTTL`、`Remove`、`Contains`、`Save`、`Flush`）：
   - 维护内存事务表 `entries map[string]*trackedEntry`（含 `kind: opNone | opAdd | opUpdate | opRemove`、`rawBytes []byte`、`value any`、`ttl time.Duration`）与 `absent map[string]struct{}`（记录本轮已确认不存在的键）；
   - **`Contains(ctx, key)`**：
     - 若命中 `entries`：当 `kind == opRemove` 返回 `(false, nil)`，否则返回 `(true, nil)`；
     - 若命中 `absent`：直接返回 `(false, nil)`（零重复 RPC）；
     - 否则调用 `client.GetActorState(ctx, ...)`：若 `len(res.Data) == 0` 记录入 `absent[key]` 并返回 `(false, nil)`；若非空则将 **`rawBytes: slices.Clone(res.Data)`** 存入 `entries[key] = &trackedEntry{kind: opNone, rawBytes: ...}` 并返回 `(true, nil)`！
   - **`Get(ctx, key, reply)`**：
     - 若命中 `entries[key]`：当 `kind == opRemove` 返回错误；若 `entry.value != nil` 通过反射赋值给 `reply`；否则直接用 `json.Unmarshal(entry.rawBytes, reply)` 反序列化已缓存字节（**零二次 `GetActorState` RPC**）！
     - 若未命中缓存且不在 `absent` 中：调用一次 `GetActorState`；**当 `len(res.Data) == 0` 时仅记录 `absent[key]` 并返回错误，严禁像 `dapr/go-sdk` 那样把零值塞进 `entries` 污染后续 `Contains`**！
   - **`Save(ctx)` / `Flush(ctx)`**：将 `opAdd` / `opUpdate` / `opRemove` 组装为 `[]*daprclient.ActorStateOperation` 调用 `client.SaveStateTransactionally`；保存成功后将变更项降级为 `opNone`（更新 `rawBytes`）并保留缓存，失败时不脏写内存状态。

### 3.2 `RunActor` 拓扑 `DependsOn` 归一化规则

1. `types.go` 扩展：
   ```go
   // NodeRunSummary 新增：
   DependsOn         []string `json:"depends_on,omitempty"`
   ParentDynamicAddr string   `json:"parent_dynamic_addr,omitempty"`

   // GetRunStateResp 新增：
   TrapDecisions []node.DecisionCard `json:"trap_decisions,omitempty"`

   // ListDecisionsReq 新增：
   Status node.DecisionCardStatus `json:"status,omitempty"`
   ```
2. 在 `seedPlanNodesRecursive` 与 `ensureNodeRecord` 中构造确定性排序去重的 `DependsOn`：
   - 仅收集同模块内 `Kind` 属于 `{"worker", "dynamic_worker", "serialized_worker", "merge", "module", "preserve"}` 的依赖节点（过滤 `source`、`sandbox`、`harness`、`model_provider`、`go_tool`、`external_tool`、`mcp_server`、`action`、`trap` 等非 `st.Nodes` 声明块），转换为 `canonicalForNode(depSpec, modulePrefix)`；
   - 当 `modulePrefix != ""` 且某子模块内节点经上述过滤后 `len(deps) == 0` 时，自动注入 `deps = []string{modulePrefix}`，确保子模块内部首层节点在 DAG 画布中连自父 `module.*` 节点而非孤立漂浮在 `Rank 0`；
   - `dynamic_worker` 展开子实例设置 `ParentDynamicAddr: canon`、`DependsOn: []string{canon}`；
   - `serialized_worker` 展开子实例设置 `ParentDynamicAddr: canon`，其中 `i == 0` 的 `DependsOn = []string{canon}`，`i > 0` 的 `DependsOn = []string{dynamicInstanceCanon(canon, keys[i-1])}`，忠实反映串行滚动链拓扑！

### 3.3 `RunActor` 外部 Git/Config I/O 锁外化与快照安全

- `lastSnapshot` 存储的 `persistedRunState` 必须与可变工作副本隔离（或通过 `cloneGetRunStateResp` 直接缓存构造好的只读投影 `*GetRunStateResp`），杜绝并发读写的 map/slice 竞态（`go test -race ./internal/actor/run/...` 必须零告警）。
- 在 `ListDecisions` 中使用 `golang.org/x/sync/errgroup`（`g.SetLimit(8)`）并发拉取候选节点的 `GetNodeState`，收集后按 `(NodeAddr, ID)` 稳定排序返回，保证输出顺序确定性。

---

## 4. 必测 TDD Red → Green 用例清单

1. **`internal/daprhost/state_manager_test.go`**：
   - 使用计数桩 `daprclient.Client` 验证：冷状态下顺序调用 `sm.Contains(ctx, "k")` + `sm.Get(ctx, "k", &dst)`，`GetActorState` 调用次数严格等于 **`1`**（而非 `2`）；
   - 验证对不存在的键先调 `sm.Get(ctx, "missing", &dst)` 返回错误后，紧接着调用 `sm.Contains(ctx, "missing")` 严格返回 `(false, nil)`（不发生缓存假阳性污染）。
2. **`internal/actor/run/run_test.go`**：
   - **拓扑边完整导出测试**：启动含 `worker.a -> dynamic_worker.fanout -> merge.main`、嵌套 `module.sub` 及 `serialized_worker` 的 Run，调用 `GetRunState` 断言各节点 `DependsOn` 与展开实例 `ParentDynamicAddr` 精确填充且无 `sandbox`/`harness` 噪声地址；
   - **`ListDecisions` 状态剪枝测试**：构造含 10 个 `SUCCEEDED`、5 个 `PENDING`、1 个 `WAITING_HUMAN` 节点的 Run，调用 `ListDecisions(ctx, &ListDecisionsReq{Status: node.DecisionCardPending})`，断言 `NodeController.GetNodeState` 仅被调用 **`1` 次**（只访问该 `WAITING_HUMAN` 节点）；不传 `Status` 时仍返回全部历史已答复卡片；
   - **并发无锁阻塞读取测试**：模拟 `GitAdapter.ResolveBranchSHA` 慢速阻塞 200ms 期间并发调用 `GetRunState`，断言 `GetRunState` 在 `< 20ms` 内立即返回最新已持久化快照且 `-race` 全绿。
