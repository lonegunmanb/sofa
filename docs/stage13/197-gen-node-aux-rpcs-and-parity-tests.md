# 分片 197：非协议辅助 RPC 透传层 `aux_rpc.go` 与全量行为等价测试

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [node-actor-formal-verification-design.md](./node-actor-formal-verification-design.md)。
> **前置依赖**：`196`。

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. 新建 `internal/actor/gen/node/aux_rpc.go`，补齐剩余 **17 个非协议辅助 RPC**，使 `internal/actor/gen/node.NodeActor` 对外暴露的导出方法集合与老包 `internal/actor/node.NodeActor` **100% 签名一致**；
  2. 将老包 `internal/actor/node` 下全部行为测试（`node_test.go`、`branch_local_fence_test.go`、`arbitration_decision_test.go`、`interjection_target_test.go`、`pause_cooperative_test.go`、`tolerations_test.go`、`device_passthrough_internal_test.go`、`session_summary_test.go`、`node_integration_test.go`）的核心行为断言移植到 `internal/actor/gen/node/`，验证 100% 行为等价；
  3. 新建 `internal/actor/gen/node/formal_tlc_test.go`（`//go:build formal`，对照 [internal/actor/gen/merge/formal_tlc_test.go](file:///d:/project/sofa/internal/actor/gen/merge/formal_tlc_test.go)），在 `gen/node` 包内直接断言 `contracts/actors/node_spec.go` 与生成代码的双向一致性及 TLC 通过。
- **严禁触碰的禁区**：
  - `aux_rpc.go` 中的任何方法**严禁修改** `ctrl.Status`、`ctrl.DispatchPhase`、`ctrl.CurrentEpoch`、`ctrl.ActiveClaim`、`ctrl.NextClaim`、`ctrl.ManualPaused`、`ctrl.PausePending`、`ctrl.PendingReleases`（保证其在 TLA+ 模型中严格是 Stuttering Step）；
  - **严禁删除或破坏**老包 `internal/actor/node/*_test.go`；
  - **本分片暂不切换** `server_cmd.go` 与跨包集成测试（留给 `199`）。

---

## 2. 保姆级实现规格

### 2.1 `internal/actor/gen/node/aux_rpc.go` 必须实现的 17 个方法清单

每个方法均遵循统一模板：
```go
a.turnMu.Lock()
defer a.turnMu.Unlock() // 若需出锁做网络/Blob I/O，提前显式 Unlock
env, err := a.loadEnvelope(ctx)
// 1. 校验 req.Epoch == env.Control.CurrentEpoch（需要围栏的方法）
// 2. 调用 internal/actor/gen/node/domain/aux_logic.go 纯函数计算新 dom 与 resp
// 3. 若有变更，仅更新 dom（及 RegisterBranch 异步模式下的 outbox），原样保留 env.Control 并 saveEnvelope
```

完整 17 个方法列表（逐一核对签名与老包 `internal/actor/node/actor.go` 完全一致）：
1. `PostBoardMessage(ctx, *nodetypes.PostBoardMessageReq) (*nodetypes.PostBoardMessageResp, error)`
2. `ListConversation(ctx, *nodetypes.ListConversationReq) (*nodetypes.ListConversationResp, error)`
3. `BootstrapSessionContext(ctx, *nodetypes.BootstrapSessionContextReq) (*nodetypes.BootstrapSessionContextResp, error)`
4. `DrainInterjections(ctx, *nodetypes.DrainInterjectionsReq) (*nodetypes.DrainInterjectionsResp, error)`
5. `HasPendingInterjections(ctx, *nodetypes.HasPendingInterjectionsReq) (*nodetypes.HasPendingInterjectionsResp, error)`
6. `BeginCheckpoint(ctx, *nodetypes.BeginCheckpointReq) (*nodetypes.BeginCheckpointResp, error)`
7. `AppendFinalSHA(ctx, *nodetypes.AppendFinalSHAReq) (*nodetypes.EpochFencedResp, error)`
8. `CompleteCheckpoint(ctx, *nodetypes.CompleteCheckpointReq) (*nodetypes.EpochFencedResp, error)`
9. `ListCheckpoints(ctx, *nodetypes.ListCheckpointsReq) (*nodetypes.ListCheckpointsResp, error)`
10. `BindMigrationStart(ctx, *nodetypes.BindMigrationStartReq) (*nodetypes.BindMigrationStartResp, error)`
11. `GetMigrationStart(ctx, *nodetypes.GetMigrationStartReq) (*nodetypes.GetMigrationStartResp, error)`
12. `RegisterWorkBranch(ctx, *nodetypes.RegisterWorkBranchReq) (*nodetypes.EpochFencedResp, error)`
13. `RegisterCheckpointBranch(ctx, *nodetypes.RegisterCheckpointBranchReq) (*nodetypes.EpochFencedResp, error)`
    - **重点检查**：与老包 `108b` 一致，本地校验分支命名与所属 Run/Node 后记录入 `dom.RegisteredWorkBranches`/`RegisteredCheckpointBranches`；若处于异步 Outbox 模式，在同一 `saveEnvelope` 中向 `NODE_TO_RUN` `Outbox` 追加 `TargetMethod = "RegisterManagedBranch"` 的行并触发 `flushOutbox`，**绝不向上同步反调 `RunActor`**；同步模式则出锁后调用 `runNotifier.RegisterManagedBranch`。
14. `SaveQCLedgerSnapshot(ctx, *nodetypes.SaveQCLedgerSnapshotReq) (*nodetypes.EpochFencedResp, error)`
15. `LoadQCLedgerSnapshot(ctx, *nodetypes.LoadQCLedgerSnapshotReq) (*nodetypes.LoadQCLedgerSnapshotResp, error)`
16. `RecordAfterSteps(ctx, *nodetypes.RecordAfterStepsReq) (*nodetypes.RecordAfterStepsResp, error)`
17. `MintScopedBlobURL(ctx, *nodetypes.MintScopedBlobURLReq) (*nodetypes.MintScopedBlobURLResp, error)`
    - **重点检查**：严格遵守 Stage 10 Track B 规则——当 `ctrl.PausePending == true` 且 `ctrl.ManualPaused == false` 且 `ctrl.Status == "RUNNING"` 时，**必须允许**签发 presigned URL，确保协作暂停期间 worker 仍可正常上传日志与检查点！

### 2.2 全量行为等价测试移植策略
- 为避免测试文件过于庞大，按功能拆分为：
  - `node_parity_test.go`（生命周期、Checkpoint、MigrationStart、Interjection、Conversation、Blob URL、QCLedger）
  - `node_arbitration_and_branch_test.go`（`duo_review` 仲裁决策、本地分支围栏与异步分支 Outbox、Tolerations 与 Device 透传）
  - `node_integration_test.go`（带 `daprhost` 内存宿主与 `RelayBus` 的端到端集成测试）
  - `formal_tlc_test.go`（`//go:build formal`，验证生成代码未漂移且 TLC 通过）

---

## 3. 精确修改文件清单

| 操作 | 相对路径 | 职责说明 |
| :---: | :--- | :--- |
| Create | `internal/actor/gen/node/aux_rpc.go` | 17 个非协议辅助 RPC 透传实现 |
| Create | `internal/actor/gen/node/node_parity_test.go`<br/>`internal/actor/gen/node/node_arbitration_and_branch_test.go`<br/>`internal/actor/gen/node/node_integration_test.go` | 与老包 100% 行为等价的单元测试与集成测试 |
| Create | `internal/actor/gen/node/formal_tlc_test.go` | `//go:build formal` 形式化验证绑定测试 |

---

## 4. 逐条验收命令（全部绿灯方可提交）

```powershell
# 1. hookspurity 零告警
go run ./cmd/hookspurity ./internal/actor/...

# 2. 新 gen/node 包全量单测 + 集成测试（含 -race）
go test -race -count=1 ./internal/actor/gen/node/...

# 3. 运行 formal_tlc_test.go
go test -tags formal -count=1 ./internal/actor/gen/node/... -run TestFormal -v

# 4. 确认老包测试依旧全绿
go test -count=1 ./internal/actor/node/...

# 5. 全仓静态质量检查
go run scripts/check-go-quality.go
```
