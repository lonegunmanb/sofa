# 分片 182：解耦并迁入 `nib/artifact` 与通用 `nib/checkpoint`

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [nib-substrate-extraction-design.md](./nib-substrate-extraction-design.md)。
> **前置依赖**：`175`、`177`。

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. 解耦并迁入 `nib/artifact`：
     - 将 `ArtifactSpec`、`ImportSpec` 等跨机非 Git 产物纯数据结构从 `internal/worker/spec` 下沉至 `nib/artifact`（`internal/worker/spec` 用 type alias 引用）；
     - 迁移 `internal/artifact` 全部打包、校验、`BlobStore` 上传/下载逻辑至 `nib/artifact`。
  2. 拆分 `internal/checkpoint`：
     - 将领域无关的检查点元数据信封（`CheckpointRecord`、序列号、`TimelineSeq`、`BlobStore` 非 Git 快照打包/恢复）抽入 `nib/checkpoint`；
     - 将依赖 `internal/git` 的 Git 提交/Epoch 分支二阶段检查点逻辑留在 `internal/checkpoint`，组合复用 `nib/checkpoint`。
- **严禁触碰的禁区**：
  - 严禁修改现有检查点 JSON 序列化字段名（保证存量 Dapr State 反序列化兼容）；
  - 严禁修改 `internal/git` 或 `NodeActor` 状态机。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Create | `nib/artifact/*.go` | 下沉 `ArtifactSpec`/`ImportSpec` 与完整 artifact 传输/校验逻辑及单测 |
| Create | `nib/checkpoint/*.go` | 抽离通用检查点信封与 `BlobStore` 快照逻辑及单测 |
| Modify | `internal/worker/spec/` | `ArtifactSpec`/`ImportSpec` 改为指向 `nib/artifact` 的 type alias |
| Modify | `internal/artifact/` | 改为指向 `nib/artifact` 的过渡 type alias 与转发 |
| Modify | `internal/checkpoint/` | 复用 `nib/checkpoint` 通用结构，仅保留 Git 检查点扩展 |

---

## 3. 核心契约与验收标准

1. `nib/artifact` 与 `nib/checkpoint` 均零 `internal/git`、零 `internal/worker/spec` 依赖。
2. 既有跨机 artifact 传输与二阶段 Git 检查点恢复单测 100% 通过。
3. 门禁验收：`go run scripts/check-go-quality.go` 全绿，且 `nibboundary ./nib/...` 零告警。
