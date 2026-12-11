# 分片 187：`nib/actor/mcpjournal`、`nib/actor/config` 下沉与 `NodeActor` 前置解耦

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [nib-substrate-extraction-design.md](./nib-substrate-extraction-design.md)（尤其 §4.3 `NodeHooks`）。
> **前置依赖**：`182`、`186`。

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. 搬迁两个小而独立的控制面辅助包至 `nib/actor/`：
     - `internal/actor/mcpjournal` → `nib/actor/mcpjournal`
     - `internal/actor/config` → `nib/actor/config`（切断对 `internal/worker/spec` 的直接依赖，改用通用配置摘要结构）
  2. 在 `internal/actor/node` 内完成**纯解耦重构**（本片暂不搬文件）：
     - 引入不透明 `CheckpointRef`、`DomainMeta json.RawMessage` 与 `NodeHooks` 接口（`ValidateStart`、`ValidateCheckpoint`、`ValidatePublish`、`BuildStartDomainPayload`）；
     - 将 `BaseSHA` 校验、受保护源分支检查、Epoch 分支归属检查与 `worker/runner`/`worker/spec` 专属类型收口为 `sofa` 的 `SofaNodeHooks` 实现，彻底移除 `internal/actor/node` 对 `internal/git`、`internal/worker/runner`、`internal/worker/spec` 的直接 import；
     - 保持 `NodeActor` 持久状态 JSON 序列化格式 100% 向后兼容。
- **严禁触碰的禁区**：
  - 本片**不**将 `internal/actor/node` 迁入 `nib/`（留给 `188`）；
  - 严禁改变任何 `NodeActor` 状态流转（`PENDING`/`QUEUED_SLOT`/`RUNNING`/`WAITING_HUMAN`/`PAUSED`/`SUCCEEDED`/`FAILED`）、`<5ms` 快速 intake、决策卡校验或 `TimelineSeq` 语义。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Create | `nib/actor/mcpjournal/*.go`、`nib/actor/config/*.go` | 迁移 `MCPEventJournalActor` 与 Actor 通用配置摘要及单测 |
| Modify | `internal/actor/mcpjournal/`、`internal/actor/config/` | 保留过渡 type alias 与转发 |
| Modify | `internal/actor/node/*.go` | 引入 `CheckpointRef`、`NodeHooks` 并在内部消除对 `git`/`worker/runner`/`worker/spec` 的导入 |
| Create / Modify | `internal/actor/node/sofa_hooks.go`（或 `internal/cli` / `internal/server` 装配处） | 提供默认 `SofaNodeHooks` 并接线 |

---

## 3. 核心契约与验收标准

1. `go list -f '{{.Imports}}' ./internal/actor/node` 中不再出现 `internal/git`、`internal/worker/runner`、`internal/worker/spec`。
2. `NodeActor` 既有全量单测（含 `Decision`、`Pause`、`Rerun`、`MintScopedBlobURL`、日记插话与跨 Epoch 回放）100% 通过。
3. 门禁验收：`go run scripts/check-go-quality.go` 全绿，且 `nibboundary ./nib/...` 零告警。
