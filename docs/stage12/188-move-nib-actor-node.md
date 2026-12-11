# 分片 188：`nib/actor/node` 下沉

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [nib-substrate-extraction-design.md](./nib-substrate-extraction-design.md)。
> **前置依赖**：`187`。

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. 将已在 `187` 完成解耦的通用 `NodeActor` 迁入 `nib/actor/node`（含 `EncodeNodeActorID`/`DecodeNodeActorID`、单调 `epoch` 栅栏、日记/插话队列、检查点序列、人工决策卡 `Decision`、`WAITING_HUMAN`、协作暂停、`MintScopedBlobURL` 与 `AckOutbox`）；
  2. 将 `SofaNodeHooks` 留在 `internal/actor/node`（或 `sofa` 专属包），原 `internal/actor/node` 对通用符号保留过渡 type alias 与转发；
  3. 补充一组无 `SofaNodeHooks`（使用 `NoopNodeHooks`）的纯 `nib/actor/node` 单测，验证非 Git 领域（如 `r42`）可直接运行 `NodeActor` 的启动、检查点、`ask human` 决策卡、日记插话与协作暂停全流程。
- **严禁触碰的禁区**：
  - 严禁触碰 `RunActor` 内部实现（留给 `189`–`190`）；
  - 严禁修改任何错误码或 Dapr Actor Type 名称。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Create | `nib/actor/node/*.go` | 迁移通用 `NodeActor` 实现与单测（全部 import 指向 `nib/*`），新增无 Git 钩子的领域无关单测 |
| Modify | `internal/actor/node/` | 保留 `SofaNodeHooks` 及指向 `nib/actor/node` 的过渡 type alias 与转发 |

---

## 3. 核心契约与验收标准

1. `nib/actor/node` 通过 `nibboundary ./nib/...` 零告警。
2. 无 Git 钩子模式下的 `NodeActor` 单测覆盖：`Start → Checkpoint → RequestDecision (WAITING_HUMAN) → SubmitDecision → DiaryMessage → Pause → Resume → Complete`。
3. 门禁验收：`go run scripts/check-go-quality.go` 全绿。
