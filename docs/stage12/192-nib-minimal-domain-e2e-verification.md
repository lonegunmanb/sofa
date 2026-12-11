# 分片 192：`nib` 最小非 Git 领域端到端闭环验证（`r42` 接入验收）

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [nib-substrate-extraction-design.md](./nib-substrate-extraction-design.md)。
> **前置依赖**：`191`。

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. 在 `nib/examples/minimal_domain` 中实现一个**完全不导入任何 `sofa/internal/...`**、无 Git 仓库的最小研究型领域应用（模拟 `r42` 的使用方式）：
     - 使用自定义 `brand.Config`（例如 `AppName: "mini-research"`、`EnvVarPrefix: "MINI_VAR_"`、`PlanExtension: ".miniplan"`）；
     - 注册自定义 `golden` HCL 块 + 自定义 `executor.NodeExecutor`（基于 `nib/blob` 检查点而非 Git）；
     - 组装 `nib/daprhost` + `nib/actor/registry` + `nib/actor/run` + `nib/actor/node` + `nib/worker/daemon` + `nib/server`；
  2. 编写端到端自动化测试（使用内存/本地桩 Harness 与本地 BlobStore，零外网依赖），验证以下完整闭环：
     - 提交 `.miniplan` 创建 Run → `ProcessRegistryActor` 槽位分配 → 自定义 `NodeExecutor` 执行；
     - 节点触发 `ask human` 进入 `WAITING_HUMAN` → 通过 `nib/server` Decision API 提交人类回答 → 节点恢复执行；
     - 写入日记插话与协作式 `Pause` / `Resume` → 节点完成并发布 `nib/artifact` → Run 进入 `SUCCEEDED`；
  3. 撰写 `nib/README.md` 简明接入指南，说明 `r42` 如何通过 `go get github.com/lonegunmanb/sofa` 接入 `nib/...` 的各个 SPI。
- **严禁触碰的禁区**：
  - 严禁在本片修改 `d:/project/r42` 仓库；
  - 严禁修改 `web/**`；
  - 严禁在 `nib/examples/minimal_domain` 中引入任何 `sofa/internal/...` 依赖。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Create | `nib/examples/minimal_domain/*.go` | 最小非 Git 领域装配示例与端到端测试 |
| Create | `nib/README.md` | `nib` 包分层说明、SPI 接入指南与 `r42` 适配指引 |
| Modify | `AGENTS.md` | 在 Sources of Truth 中登记 Stage 12（`docs/stage12/`）索引 |

---

## 3. 核心契约与验收标准

1. `nib/examples/minimal_domain` 仅依赖标准库、第三方库、`pkg/harnessplugin` 与 `github.com/lonegunmanb/sofa/nib/...`，通过 `nibboundary ./nib/...` 零告警。
2. `go test ./nib/examples/minimal_domain/... -v -count=1` 完整跑通「提交计划 → 分布式槽位派发 → `ask human` 挂起与回答 → 协作暂停/恢复 → Artifact 发布 → Run 成功」全链路。
3. 门禁验收：`go run scripts/check-go-quality.go` 全仓绿。
