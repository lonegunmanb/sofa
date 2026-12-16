# 分片 217：外部 Go Module 跨仓共享集群异构混部验收

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [nib-standalone-scheduler-decoupling-design.md](./nib-standalone-scheduler-decoupling-design.md)。
> **所属阶段**：阶段 H（删除旧实现、全套混沌转绿与跨仓接入总验收）
> **前置依赖**：`216b`。
> **工作量预算**：`C=3, B=3, L=0 (全新独立验收模块), S=2, G=2 => SWU=10`（上限 `<=12`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  以独立外部 Go Module 的形式验证 `github.com/lonegunmanb/sofa/nib/...` 与 `github.com/lonegunmanb/sofa/pkg/nibexecutor/v1` 可被外部上层应用（模拟 `r42`）零耦合复用，并与 `sofa` 共享同一套 `nib` Worker 集群安全混部：
  1. 构建独立 Go Module 验收工程（如 `tests/external_module_acceptance/` 独立 `go.mod`，通过 `replace` 指向当前仓库根目录），**仅允许 import `github.com/lonegunmanb/sofa/nib/...` 与 `github.com/lonegunmanb/sofa/pkg/...`**，零 `sofa/internal/...`、零 `golden`、零 `hcl/v2`、零 `go-cty`；
  2. 在该外部模块中编译独立外部执行器插件二进制（如 `ext.research.v1`），通过 `ProcessExecutor` 挂载至集群中的 `nib worker`：
     - 节点 A：挂载 `ext.research.v1` + 虚拟 GPU；
     - 节点 B：挂载 `sofa.worker.v1` + `ext.research.v1` + 虚拟 GPU；
  3. 并发混合派发 `sofa` 任务与外部模块任务，自动化断言：
     - ① 外部模块零 `sofa/internal` 与零 `golden` 依赖编译通过；
     - ② `SupportedExecutors` 精准隔离（`sofa.worker.v1` 绝不派发到仅装 `ext.research.v1` 的节点 A，节点 A 拒绝计数 `UnsupportedExecutor` 准确）；
     - ③ 虚拟 GPU 与 CPU/RAM 多维资源隔离、混部压测下零超卖、释放后资源 100% 归零；
     - ④ 两个上层 `OwnerRef.Namespace`（`"sofa"` 与 `"ext"`）之间的 `SecretRefs` 与 `ArtifactPin` 互不越界；
  4. 在验收文档中明确注明：真实 `r42` 仓库的接入升级作为独立下游仓库验收项，不在此仓直接修改 `r42`。
- **严禁触碰的禁区**：
  - 严禁修改外部 `r42` 仓库代码；
  - 严禁在独立外部模块中导入任何 `sofa/internal/...` 或 `golden`/`hcl`/`go-cty`。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Create | `tests/external_module_acceptance/go.mod` | 独立 Go Module 定义（仅引用 `sofa/nib/...` 与 `sofa/pkg/...`） |
| Create | `tests/external_module_acceptance/cmd/ext-executor/main.go` | 独立外部 `ext.research.v1` 执行器插件二进制 |
| Create | `tests/external_module_acceptance/shared_cluster_test.go` | 外部模块与 `sofa` 混合并发派单、`SupportedExecutors` 与 GPU 异构隔离压测验收测试 |
| Create | `tests/external_module_acceptance/README.md` | 外部模块接入验证说明与下游 `r42` 仓库独立验收指引 |

---

## 3. 核心契约与验收标准

1. 在 `tests/external_module_acceptance` 目录内执行 `go list -deps ./...` 确认 0 个 `sofa/internal/...` 与 0 个 `golden`/`hcl`/`go-cty` 依赖。
2. 异构混部压测中，`sofa` 任务与外部模块任务并发运行 100% 通过，`SupportedExecutors`、`OwnerRef` 权限边界与 GPU 资源账本零越界、释放后 100% 归零。
3. 门禁验收：`go run scripts/check-go-quality.go` 全绿。
