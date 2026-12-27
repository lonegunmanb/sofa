# 分片 281a：`nib/checkpoint` 剥离 Git 与 QC 领域字段（保留纯通用 `CheckpointEnvelope`）

> **上位规范**：执行本分片前必须完整通读 [nib-universal-platform-design.md](./nib-universal-platform-design.md)（§1、§2）。
> **所属阶段**：Stage 17 Track A（`nib` 去 `sofa` 领域化清理）
> **前置依赖**：无。
> **工作量预算**：`C=2, B=2, L=1 (核心修改面 nib/checkpoint/{record.go(149), selection.go(91), gatekeeper.go(60)} + internal/checkpoint/model.go(68) ≈ 368 LOC，其余 7 个 internal 文件均为 1–5 行 import 切换，净 Diff ~250–350 LOC), S=1, G=0 => SWU=6`（上限 `<=12`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. **将 `nib/checkpoint` 精简为纯领域无关的通用进度信封包**：
     - 在 `nib/checkpoint/record.go` 中保留领域中立的 `Status`、`StatusPending`、`StatusComplete`、`ErrStaleEpoch`、`ErrNoAlignedCheckpoint`、`DiaryInput`、`CloneObjectMeta`、`CloneDiaryInput`，将 `CheckpointEnvelope` 定义为唯一通用记录结构（含不透明扩展槽 `DomainMeta json.RawMessage`）并提供显式深拷贝方法：
       ```go
       type CheckpointEnvelope struct {
           Seq               uint64           `json:"seq"`
           TimelineSeq       uint64           `json:"timeline_seq,omitempty"`
           Epoch             uint64           `json:"epoch"`
           ArtifactsSnapshot *blob.ObjectMeta `json:"artifacts_snapshot,omitempty"`
           Diary             DiaryInput       `json:"diary"`
           Status            Status           `json:"status"`
           DomainMeta        json.RawMessage  `json:"domain_meta,omitempty"`
       }

       func (e CheckpointEnvelope) Clone() CheckpointEnvelope {
           out := e
           out.ArtifactsSnapshot = CloneObjectMeta(e.ArtifactsSnapshot)
           out.Diary = CloneDiaryInput(e.Diary)
           if e.DomainMeta != nil {
               out.DomainMeta = append(json.RawMessage(nil), e.DomainMeta...)
           }
           return out
       }
       ```
       从 `nib/checkpoint/record.go` 移除 `CheckpointRecord`、`CloneRecords` 以及全部 Git/QC 字段（`Branch`、`BaseSHA`、`InitialSHA`、`FinalSHA`、`CommitSHA`、`QCReprosSnapshot`、`ConsecutivePedanticRounds`、`QCCircuitBroken`、`QCLedgerSnapshot`）；
     - 从 `nib/checkpoint/selection.go` 移除 Git 专属的 `commitSHALowerPattern`、`IsValidCommitSHA` 与 `ValidatePromotableRecord`（保留纯通用的 `Candidate`、`IsLifecycleMarker`、`OrderedCandidates`）；
     - **保持 `nib/checkpoint/gatekeeper.go` 编译自洽直至分片 `285`**：`nib/checkpoint/gatekeeper.go:46` 原调用 `IsValidCommitSHA(v.TreeSHA)`，本片在 `gatekeeper.go` 内联私有辅助函数 `isValidLowerHexSHA(sha string) bool` 替代该调用，确保 `nib/checkpoint` 零编译错误（`gatekeeper.go` 整文件随 `285` 移除 `nib/worker/execute.go` `PutMarker` 校验时一并迁出）。
  2. **将 `sofa` 专属 `CheckpointRecord`（含全部历史 Dapr JSON tag）与 Git 晋升校验迁回 `internal/checkpoint/model.go` 并更新全部调用方**：
     - 在 `internal/checkpoint/model.go` 本地定义 `CheckpointRecord`（逐字段、逐 JSON tag 保留原 `Seq`/`TimelineSeq`/`Epoch`/`Branch`/`BaseSHA`/`InitialSHA`/`FinalSHA`/`CommitSHA`/`ArtifactsSnapshot`/`QCReprosSnapshot`/`Diary`/`Status`/`ConsecutivePedanticRounds`/`QCCircuitBroken`/`QCLedgerSnapshot`，100% 兼容历史 Dapr StateStore 反序列化）、`(CheckpointRecord).Clone()`、`CloneRecords`、`IsValidCommitSHA` 与 `ValidatePromotableRecord`（同时移除旧的 `type CheckpointRecord = nibcheckpoint.CheckpointRecord` 别名）；
     - 切换全部 `internal/` 中直接引用 `nib/checkpoint.CheckpointRecord` / `ValidatePromotableRecord` / `IsValidCommitSHA` 的调用方至 `internal/checkpoint`（对同时使用 `Candidate`/`OrderedCandidates`/`IsLifecycleMarker`/`Gatekeeper*` 的文件采用双 import：`checkpoint "github.com/lonegunmanb/sofa/internal/checkpoint"` 与 `nibcheckpoint "github.com/lonegunmanb/sofa/nib/checkpoint"`）：
       - `internal/actor/run/node_types.go`（`L23, 775, 971, 1021`）
       - `internal/actor/run/force_succeed.go`（双 import）
       - `internal/actor/run/run_actor.go`（`L49, 10644-10687`，双 import）
       - `internal/server/handlers.go`（`L37, 620, 1938, 1947, 1966, 2046`）
       - `internal/server/nib_node_projection.go`（双 import）
       - `internal/examples/minimal_domain/mini_node.go`（`L13, 38`）、`executor.go` 与 `mini_node_state.go`（因三者实现 `internal/worker/runner.NodeControlPlane` 与 `internal/actor/run` 响应体且访问 Git 字段，统一切换至 `internal/checkpoint`）。
- **严禁触碰的禁区**：
  - 严禁删除 `nib/checkpoint/gatekeeper.go`（留待分片 `285` 随 `nib/worker/execute.go` 同步迁出）；
  - 严禁触碰 `nib/checkpoint/snapshot.go`（已验证 34 行纯通用零耦合）；
  - 严禁触碰 `nib/actor/registry`、`nib/brand`、`nib/server/blobs`（留待分片 `281b`），严禁 `nib/...` 导入 `internal/...`。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Modify | `nib/checkpoint/record.go` | 精简为领域中立 `CheckpointEnvelope`（含 `DomainMeta json.RawMessage`）与 `Clone()`；移除 `CheckpointRecord`/`CloneRecords` 及 Git/QC 字段 |
| Modify | `nib/checkpoint/selection.go` | 移除 `commitSHALowerPattern`、`IsValidCommitSHA` 与 `ValidatePromotableRecord` |
| Modify | `nib/checkpoint/gatekeeper.go` | `L46` 用包内私有 `isValidLowerHexSHA` 替换已迁出的 `IsValidCommitSHA` |
| Create | `nib/checkpoint/record_test.go` | 验证 `CheckpointEnvelope` + `DomainMeta` JSON 往返与 `Clone()` 深拷贝隔离 |
| Modify | `internal/checkpoint/model.go` | 本地定义完整兼容 Dapr JSON 的 `CheckpointRecord`、`Clone()`、`CloneRecords`、`IsValidCommitSHA` 与 `ValidatePromotableRecord` |
| Modify | `internal/actor/run/node_types.go` | `L23`/`L775`/`L971`/`L1021` 切换为导入 `internal/checkpoint` |
| Modify | `internal/actor/run/force_succeed.go` | 双 import 区分 `internal/checkpoint`（`CheckpointRecord`/`ValidatePromotableRecord`）与 `nibcheckpoint`（`Gatekeeper*`/`CloneObjectMeta`） |
| Modify | `internal/actor/run/run_actor.go` | `L49`/`L10644-10687` 双 import 区分 `CheckpointRecord` 与通用 `Candidate`/`OrderedCandidates`/`IsLifecycleMarker` |
| Modify | `internal/server/handlers.go` | `L37`/`L620`/`L1938-2046` 切换为导入 `internal/checkpoint` |
| Modify | `internal/server/nib_node_projection.go` | 双 import 区分 `CheckpointRecord`/`ValidatePromotableRecord` 与通用 `Candidate`/`OrderedCandidates`/`Gatekeeper*` |
| Modify | `internal/examples/minimal_domain/mini_node.go` | `L13`/`L38` 切换为导入 `internal/checkpoint` |
| Modify | `internal/examples/minimal_domain/executor.go` | 切换为导入 `internal/checkpoint` |
| Modify | `internal/examples/minimal_domain/mini_node_state.go` | 切换为导入 `internal/checkpoint` |

---

## 3. 实施要点与验收门禁

1. **Dapr 状态字节级兼容**：`internal/checkpoint.CheckpointRecord` 的全部 JSON tag 必须与原 `nib/checkpoint.CheckpointRecord` 逐字节一致；`nib/checkpoint.CheckpointEnvelope.Clone()` 必须独立拷贝 `DomainMeta` 切片，防止调用方修改底层字节污染缓存。
2. **残留审计**：完成后 `nib/checkpoint/{record.go, selection.go}` 中 `Branch`、`BaseSHA`、`InitialSHA`、`FinalSHA`、`CommitSHA`、`QCRepros`、`Pedantic`、`QCCircuit`、`QCLedger`、`ValidatePromotableRecord`、`CheckpointRecord` 命中数均为 **`0`**。
3. **验收命令**：
   - `go test -race ./nib/checkpoint/... ./internal/checkpoint/... ./internal/actor/run/... ./internal/server/... ./internal/examples/minimal_domain/...`
   - `go run ./cmd/nibboundary ./nib/...`
   - `go run ./scripts/check-go-quality.go`
