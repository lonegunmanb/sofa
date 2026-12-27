# 分片 294a：`TaskSpec.Run` / 血缘元数据契约与纯 Go `RunStore` 存储层（`Memory` / `File` / `Dapr`）

> **上位规范**：执行本分片前必须完整通读 [nib-universal-platform-design.md](./nib-universal-platform-design.md)（§4.1、§5.1）与前置分片 [290a-task-actor-waiting-deps-tla.md](./290a-task-actor-waiting-deps-tla.md)、[293a-event-journal-store-backends.md](./293a-event-journal-store-backends.md)。
> **所属阶段**：Stage 17 Track D（轻量 `Run` 分组与混合拓扑第 1 片：`nib/model` 展示/分组字段扩展、冻结 Run/Topology DTO 与零 SQLite 三后端 `RunStore`）
> **前置依赖**：`290a`、`293a`。
> **工作量预算**：`C=3 (TaskSpec RunRef/血缘字段与 cloneSpec / 冻结 Run+Topology DTO / Memory+File+Dapr 三后端 RunStore), B=1 (Dapr StateStore 边界), L=1 (实测存量非测试代码: nib/model/task.go(396) + nib/actor/task/domain/state.go(186) + nib/client/types.go(232) = 814 LOC <= 1,500；其余均为新建 nib/server/run_store*.go), S=2 (RunID 跨 Namespace 归属冲突防护、Windows 安全原子落盘与 Dapr ETag 缓存/3MiB 裁剪重试), G=0 => SWU=7`（上限 `<=12`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. **扩展 `nib/model.TaskSpec` 轻量分组与逻辑血缘字段并同步深拷贝（`nib/model/task.go`、`nib/actor/task/domain/state.go`）**：
     - 在 `nib/model/task.go` 新增零领域依赖的 `RunRef` 与 `TaskSpec` 4 个 `omitempty` 字段（100% 向后兼容存量 JSON 与 `TaskID` 计算——**`TaskID(owner, generation)` 哈希公式严禁改动**）：
       ```go
       type RunRef struct {
           RunID       string `json:"run_id"`
           Service     string `json:"service,omitempty"`
           RunKind     string `json:"run_kind,omitempty"`
           DisplayName string `json:"display_name,omitempty"`
       }
       ```
       `TaskSpec` 新增：
       ```go
       Run           *RunRef  `json:"run,omitempty"`
       TaskKind      string   `json:"task_kind,omitempty"`
       DisplayName   string   `json:"display_name,omitempty"`
       ParentTaskIDs []string `json:"parent_task_ids,omitempty"` // 动态 DAG 纯展示逻辑血缘边
       ```
     - **严格校验规则（纯 Go 无包级正则，兼容 `hookspurity` 与 URL 路径安全）**：
       - `RunRef.Validate()`：`RunID` 必填且无首尾空白，长度 `1..128`，仅允许 ASCII `[A-Za-z0-9._:@-]`，严禁 `"."`、`".."`、`/`、`\`、空白或控制字符（保障 `/api/v1/runs/{run_id}` 路径安全）；`Service` / `RunKind` 可选，非空时无首尾空白、长度 `<= 64`、仅允许 `[A-Za-z0-9._-]` 且**严禁 `"."` 与 `".."`**（保障 `295` `/api/v1/schemas/{service}/{executor}` 路径安全）；`DisplayName` 可选，长度 `<= 256`、合法 UTF-8 且不含控制字符（`< 0x20` 或 `0x7f`）；
       - `TaskSpec.Validate()`：若 `t.Run != nil` 调用 `t.Run.Validate()`；`TaskKind` 非空时无首尾空白、`<= 64`、仅允许 `[A-Za-z0-9._:/-]`；`DisplayName` 非空时 `<= 256`、合法 UTF-8 且无控制字符；`ParentTaskIDs` 上限 **`64`** 条，每项非空且无首尾空白、禁止自引用（`id == t.TaskID`）且禁止重复项；
     - 在 `nib/actor/task/domain/state.go` `cloneSpec`（`L160-168`）中深拷贝 `*in.Run`（非 nil 时复制结构体）与 `in.ParentTaskIDs`（`append([]string(nil), ...)`），杜绝 `SaveAtomic` 失败回滚污染内存态（零 `TaskCtrl`/TLA+ 变动）。
  2. **冻结 `Run` 与混合拓扑线协议 DTO（`nib/client/types.go`）**：
     - 在 `nib/client/types.go` 冻结以下结构体（供 `nib/server` 以类型别名零漂移复用；响应结构体中 `omitempty` 的 slice/map 字段按 `nib/client/types.go` 既有惯例加 `//nolint:tmgocheck` 满足 `check-go-quality.go`）：
       ```go
       const (
           TopologyEdgeScheduling = "scheduling" // 来自 TaskSpec.DependsOn（实线）
           TopologyEdgeLogical    = "logical"    // 来自 ParentTaskIDs 或 PlannedNodes[].DependsOn（虚线）
           RunNodeStatusPlanned   = "PLANNED"
       )

       type PlannedNode struct {
           TaskID        string   `json:"task_id"`
           TaskKind      string   `json:"task_kind,omitempty"`
           Executor      string   `json:"executor,omitempty"`
           DisplayName   string   `json:"display_name,omitempty"`
           DependsOn     []string `json:"depends_on,omitempty"`
           ParentTaskIDs []string `json:"parent_task_ids,omitempty"`
       }

       type RunRecord struct {
           RunID        string            `json:"run_id"`
           Namespace    string            `json:"namespace"`
           Service      string            `json:"service,omitempty"`
           RunKind      string            `json:"run_kind,omitempty"`
           DisplayName  string            `json:"display_name,omitempty"`
           Labels       map[string]string `json:"labels,omitempty"`
           PlannedNodes []PlannedNode     `json:"planned_nodes,omitempty"`
           TaskIDs      []string          `json:"task_ids,omitempty"`
           CreatedAt    time.Time         `json:"created_at"`
           UpdatedAt    time.Time         `json:"updated_at"`
       }

       type UpsertRunRequest struct {
           RunID        string            `json:"run_id"`
           Namespace    string            `json:"namespace"`
           Service      string            `json:"service,omitempty"`
           RunKind      string            `json:"run_kind,omitempty"`
           DisplayName  string            `json:"display_name,omitempty"`
           Labels       map[string]string `json:"labels,omitempty"`
           PlannedNodes []PlannedNode     `json:"planned_nodes,omitempty"`
       }

       type RunSummary struct {
           RunRecord
           Status     string         `json:"status"`
           TaskCounts map[string]int `json:"task_counts,omitempty"`
       }

       type RunFilter struct {
           Namespace string
           Service   string
           RunKind   string
           Status    string
           Limit     int
       }

       type ListRunsResponse struct {
           Runs []RunSummary `json:"runs"`
       }

       type TopologyEdge struct {
           From      string `json:"from"`
           To        string `json:"to"`
           EdgeKind  string `json:"edge_kind"`
           Condition string `json:"condition,omitempty"`
       }

       type TopologyNode struct {
           TaskID            string            `json:"task_id"`
           Generation        uint64            `json:"generation,omitempty"`
           Attempt           uint64            `json:"attempt,omitempty"`
           Planned           bool              `json:"planned"`
           Executor          string            `json:"executor,omitempty"`
           TaskKind          string            `json:"task_kind,omitempty"`
           DisplayName       string            `json:"display_name,omitempty"`
           Status            string            `json:"status"`
           Ready             bool              `json:"ready,omitempty"`
           ReadinessMessage  string            `json:"readiness_message,omitempty"`
           TerminationReason string            `json:"termination_reason,omitempty"`
           LastAttemptReason string            `json:"last_attempt_reason,omitempty"`
           StatusAnnotations map[string]string `json:"status_annotations,omitempty"`
           SchemaRef         string            `json:"schema_ref,omitempty"`
           StageSnapshot     json.RawMessage   `json:"stage_snapshot,omitempty"`
           CreatedAt         time.Time         `json:"created_at,omitempty"`
           UpdatedAt         time.Time         `json:"updated_at,omitempty"`
       }

       type RunTopologyResponse struct {
           Run   RunSummary     `json:"run"`
           Nodes []TopologyNode `json:"nodes"`
           Edges []TopologyEdge `json:"edges"`
       }
       ```
  3. **实现纯 Go 零 SQLite `RunStore` 三后端（新建 `nib/server/run_store{,_file,_dapr}.go`）与完整分层单测**：
     - **`nib/server/run_store.go`** 定义：
       - 配置与哨兵错误：`RunStoreConfig{MaxRuns int (默认 1000), MaxPayloadBytes int (Dapr 后端默认 3 << 20), Clock func() time.Time}`、`ErrRunNamespaceConflict`、`ErrInvalidRunRecord`、`ErrRunPayloadTooLarge`（构造器：`NewMemoryRunStore(cfg)`、`NewFileRunStore(path, cfg)`、`NewDaprRunStore(client, cfg)`）；
       - `RunStore` 接口（纯聚合存储，无业务状态机）：
         ```go
         type RunStore interface {
             Upsert(ctx context.Context, req client.UpsertRunRequest, replacePlanned bool) (client.RunRecord, error)
             AttachTasks(ctx context.Context, runRef model.RunRef, namespace string, taskIDs []string) (client.RunRecord, error)
             Get(ctx context.Context, runID string) (client.RunRecord, bool, error)
             List(ctx context.Context) ([]client.RunRecord, error)
             Close() error
         }
         ```
       - **精确校验、错误分类与深拷贝合并契约（`Upsert`/`AttachTasks` 所有输入校验失败均必须包装 `ErrInvalidRunRecord`）**：
         - `Namespace`：长度 `1..64`、无首尾空白、ASCII `[A-Za-z0-9._-]` 且严禁 `"."`、`".."`、`"*"`；
         - `Upsert`：以 `model.RunRef{RunID, Service, RunKind, DisplayName}.Validate()` 校验元数据；`Labels` 上限 `32` 项、key 匹配 `^[A-Za-z0-9][A-Za-z0-9._:/-]{0,63}$`（纯 ASCII 循环，同 `289a` `StatusAnnotations`）、value 为合法 UTF-8 且 JSON 序列化总字节 `<= 8192`；`PlannedNodes` 上限 `256` 项，每项 `TaskID` 非空无首尾空白且批内唯一、`TaskKind`/`DisplayName` 遵循 `TaskSpec` 规则、`DependsOn` 与 `ParentTaskIDs` 各上限 `64` 项（非空、无首尾空白、禁止自引用、禁止重复）；
         - **不可变 `Namespace` 归属**：若 `runID` 已存在且 `existing.Namespace != incoming.Namespace`，一律返回 **`ErrRunNamespaceConflict`**；
         - **`Upsert(..., replacePlanned)` 精确语义**：新建时存储深拷贝后的 `req.PlannedNodes`（非空）；已存在时保留 `CreatedAt` 与 `TaskIDs`，仅更新非空 `Service`/`RunKind`/`DisplayName`（空串不擦除已有值），`Labels != nil` 时深拷贝替换（`nil` 保留、空 map 清空）；`PlannedNodes` 当 `replacePlanned == true` 时仅在 `req.PlannedNodes != nil` 时替换（`nil` 保留已有规划、非 nil 空切片 `[]PlannedNode{}` 显式清空，与 `Labels` 语义对称），当 `replacePlanned == false` 时保留非空既有 `PlannedNodes`（仅当既有为空且 `len(req.PlannedNodes) > 0` 时填充）；更新 `UpdatedAt = now.UTC()`；
         - **`AttachTasks` 精确语义**：校验 `runRef.Validate()` + `Namespace`；校验每条 `taskID` 非空且无首尾空白（`len(taskIDs) == 0` 仍校验并幂等创建/返回 `RunRecord` 而不追加任务）；**先去重合并 `TaskIDs` 再校验 `len(merged.TaskIDs) <= 4096`**（避免对已满 4096 任务的 Run 做幂等重试被误拒）；仅在既有 `Service`/`RunKind`/`DisplayName` 为空时从 `runRef` 补填；
         - 完整深拷贝：`cloneRunRecord` 除克隆 `Labels`/`TaskIDs`/`PlannedNodes` 外，必须递归克隆每个 `PlannedNode` 内部的 `DependsOn` 与 `ParentTaskIDs`；`List` 始终按 `UpdatedAt` 降序、`RunID` 升序返回非 nil 深拷贝切片 `[]client.RunRecord{}`；
     - **`nib/server/run_store_file.go`** 实现 **`FileRunStore`**（镜像 `FileDecisionStore` + Windows 安全重试替换）：
       - 持久化 `{Version: 1, Runs: []RunRecord}` 至 `path`；写路径先对 `candidate` 执行 `persistLocked`（`0o600` 临时文件 + `Sync` + `Close` + 复用 `293a` Windows 重试替换助手，零长期持有打开句柄），**落盘成功后再更新内存 `s.items`**（失败绝不脏污内存）；`load()` 校验 `Version`、非空 `RunID`/`Namespace` 并拒绝重复 `RunID`；
     - **`nib/server/run_store_dapr.go`** 实现 **`DaprRunStore`**（复用 `293a` 的 `DaprStateClient` 与懒求值 `DaprStateClientAdapter`）：
       - 持久化键 `"nib:runs:v1"` 于 `daprhost.StateStoreComponentName`（`"sofa-statestore"`），首写传 `Etag: nil` + `StateConcurrencyFirstWrite`/`StateConsistencyStrong`，最多 `8` 轮乐观并发重试；
       - **有界裁剪防 Dapr 4 MiB 断崖**：当运行数超 `MaxRuns` 或序列化字节超 `MaxPayloadBytes`（默认 `3 MiB`）时按最旧 `UpdatedAt` 淘汰其他 Run（**绝不淘汰本次写入的 `runID`**，循环守卫 `len(runs) > 1`；若仅剩当前单条 Run 仍超 `MaxPayloadBytes` 返回 `ErrRunPayloadTooLarge`）；
       - **严格 ETag 缓存与早停契约**：(a) `Get`/`List` 仅当 `item != nil && len(item.Value) > 0 && item.Etag != "" && item.Etag == cachedEtag` 时命中内存缓存（缺失/空值清空缓存并返回空）；(b) `SaveBulkState` 成功后立即清空 `cachedEtag = ""` 强制下次读刷新最新 ETag；(c) 遇 `ErrRunNamespaceConflict`、`ErrInvalidRunRecord`、`ErrRunPayloadTooLarge` 或 `ctx.Err()` 立即中止循环不重试；
     - 新增三份单测：
       - `nib/model/run_ref_test.go`：覆盖 `RunRef`（含 `Service`/`RunKind` 拒 `"."`/`".."`）、`TaskKind`/`DisplayName`、`ParentTaskIDs` 边界与 `TaskID` 不变性；
       - `nib/actor/task/domain/state_test.go`：覆盖 `State.Clone()`、`cloneSpec` 与 `Project` 对 `Spec.Run` 和 `Spec.ParentTaskIDs` 的深拷贝隔离；
       - `nib/server/run_store_test.go`：覆盖 `Memory`/`File`/`Dapr` 三后端的 `Upsert`（含 `replacePlanned` `nil` vs `[]` 语义）/`AttachTasks`（含去重后 4096 上限与 `len==0`）/`Get`/`List`、跨 NS `ErrRunNamespaceConflict`、`ErrInvalidRunRecord` 包装、`FileRunStore` 写失败不脏内存/重复 `RunID` 拒绝/重启恢复，以及 `DaprRunStore` 首写 `Etag: nil`、8 轮并发重试、ETag 缓存失效、`MaxRuns`/`3 MiB` 淘汰与 `ErrRunPayloadTooLarge`。
- **严禁触碰的禁区**：
  - 严禁修改 `model.TaskID(owner, generation)` 确定性哈希公式或引入任何领域特定词汇（`sofa`/`r42`/`nerv`）；
  - 严禁在 `RunStore` 中实现业务状态机或引入 SQLite/CGo；
  - 严禁在本片修改 `nib/server/{server,handlers,batch}.go`、`nib/client/runs.go` 或 `cmd/nib/server_cmd.go`（留待紧邻分片 `294b` 完成）。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Modify | `nib/model/task.go` | 新增 `RunRef`（含路径安全 `Validate()`）与 `TaskSpec` 4 个可选分组/血缘字段并在 `TaskSpec.Validate()` 校验 |
| Modify | `nib/actor/task/domain/state.go` | `L160-168` `cloneSpec` 深拷贝 `Run *RunRef` 与 `ParentTaskIDs []string` |
| Modify | `nib/client/types.go` | 冻结 `PlannedNode`/`RunRecord`/`UpsertRunRequest`/`RunSummary`/`RunFilter`/`ListRunsResponse`/`TopologyNode`/`TopologyEdge`/`RunTopologyResponse` |
| Create | `nib/server/run_store.go` | 定义 `RunStoreConfig`/`RunStore`、3 个哨兵错误、严格校验/深拷贝合并助手与 `MemoryRunStore` |
| Create | `nib/server/run_store_file.go` | 实现 Windows 安全的 `FileRunStore`（先持久化后更新内存、`0o600` 原子替换、重复 `RunID` 拦截与重启恢复） |
| Create | `nib/server/run_store_dapr.go` | 实现 `DaprRunStore`（首写 `Etag: nil`、确定性错误早停、ETag 缓存失效与 `MaxRuns`/`3 MiB` 有界淘汰） |
| Create | `nib/model/run_ref_test.go` | 覆盖 `RunRef`（含 `"."`/`".."` 拦截）、`TaskKind`/`DisplayName`、`ParentTaskIDs` 边界与 `TaskID` 不变性单测 |
| Create | `nib/actor/task/domain/state_test.go` | 覆盖 `State.Clone()`、`cloneSpec` 与 `Project` 对 `Spec.Run` / `Spec.ParentTaskIDs` 的深拷贝隔离单测 |
| Create | `nib/server/run_store_test.go` | 覆盖 `Memory`/`File`/`Dapr` 三后端、`replacePlanned` 语义、跨 NS 冲突、ETag 并发/缓存与 `3 MiB` 保护单测 |

---

## 3. 实施要点与验收门禁

1. **领域无关、不可变归属与有界存储纪律**：所有新增/修改生产函数严格满足 `funlen <= 80`、`gocognit <= 30` 且通过 `hookspurity`；`RunID`/`Service`/`RunKind`/`Namespace` 严禁 `"."`/`".."` 及路径分隔符；`RunRecord.Namespace` 创建后不可变（冲突必返 `ErrRunNamespaceConflict`）；`cloneRunRecord` 必须深拷贝 `PlannedNode` 内部切片；`DaprRunStore` 必须遵守 `MaxRuns`/`3 MiB` 有界裁剪与 ETag 写后失效规则。
2. **验收命令**：
   - `go test -race ./nib/model/... ./nib/actor/task/... ./nib/server/... ./nib/client/...`
   - `go run ./cmd/hookspurity ./nib/actor/task/domain/...`
   - `go run ./cmd/nibboundary ./nib/...`
   - `go run ./scripts/check-go-quality.go`
