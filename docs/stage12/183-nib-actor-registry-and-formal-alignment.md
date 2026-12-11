# 分片 183：`nib/actor/registry` 下沉与 TLA+ 形式化验证对齐

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [nib-substrate-extraction-design.md](./nib-substrate-extraction-design.md)。
> **前置依赖**：`176`、`177`、`179`。

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. 将 `ProcessRegistryActor` 的公共 DTO 与生成代码迁入 `nib/actor/registry`（含 `nib/actor/registry/domain`）：
     - 合并或清晰分层迁移 `internal/actor/registry` 与 `internal/actor/gen/registry` 到 `nib/actor/registry`（保留 `domain` 子包供 `hookspurity` 与 `specgen` 扫描）；
     - 在原 `internal/actor/registry` 与 `internal/actor/gen/registry` 保留过渡 type alias 与转发；
  2. 同步对齐 `contracts/actors`、`tools/linters/hookspurity`（同时识别 `nib/actor/*/domain`）、`nib/specgen` 与 `.github/workflows/formal-actor-specs.yml` 路径；
  3. 重新校验 `verification/tla/generated/proofs.lock.json` 与代码生成一致性（零语义漂移）。
- **严禁触碰的禁区**：
  - 严禁修改 `ProcessRegistryActor` 任何状态机逻辑（三态 `HEALTHY`/`SUSPECT`/`DEAD`、7 维拒绝漏斗、taints/tolerations、`ActiveDrain`、`PendingDeadAcks`、`ProbeNonce`）；
  - 严禁将 `MergeActor`（`internal/actor/gen/merge`）迁入 `nib/`。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Create | `nib/actor/registry/*.go`、`nib/actor/registry/domain/*.go` | 迁移 `ProcessRegistryActor` DTO、纯域逻辑、生成代码与单测 |
| Modify | `tools/linters/hookspurity/analyzer.go`、`analyzer_test.go` | 扩展目标路径匹配，覆盖 `nib/actor/*/domain`（保持原 `internal/actor/*/domain` 不变） |
| Modify | `contracts/actors/*`、`nib/specgen/*`、`.github/workflows/formal-actor-specs.yml` | 对齐 `registry` 生成目标路径与校验命令 |
| Modify | `internal/actor/registry/`、`internal/actor/gen/registry/` | 保留过渡 type alias 与转发 |

---

## 3. 核心契约与验收标准

1. `hookspurity` 对 `nib/actor/registry/domain` 与 `internal/actor/gen/merge/domain` 均零告警通过。
2. `ProcessRegistryActor` 全量单测、污点/容忍度调度测试与 `MergeActor x ProcessRegistryActor` 组合测试 100% 通过。
3. 门禁验收：`go run scripts/check-go-quality.go` 全绿，且 `nibboundary ./nib/...` 零告警。
