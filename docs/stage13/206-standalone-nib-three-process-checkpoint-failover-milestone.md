# 分片 206：首个核心里程碑 — 零 `sofa` 独立 `nib` 三进程 9 步故障接管演示

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [nib-standalone-scheduler-decoupling-design.md](./nib-standalone-scheduler-decoupling-design.md)。
> **所属阶段**：阶段 E（独立 `nib` 最小工作面服务 — 首个核心里程碑）
> **前置依赖**：`205`。

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  严格按设计文档第 7 章要求，在触碰 `sofa` 生产链路切换或删除任何旧版 `NodeActor` 之前，完整交付并全自动跑通**完全不启动 `sofa server`、无需 Git、无需 HCL、无需 LLM 的独立 `nib` 三进程 9 步检查点换机接管与重启查询里程碑**：
  1. 在 `nib/examples/checkpoint_failover` 实现：
     - 纯计算 `BuiltinExecutor`（如 `nib.demo.v1`）：定期推进计算步数，每步提交二阶段持久化检查点（记录已完成步数与确定性产物摘要），启动时若存在上一 `Attempt` 的检查点则精确续算（严禁重头算）；
     - 独立 Go 示例客户端：调用 `nib/client` 提交任务后**立即退出进程**，并在后续支持重新运行以查询终态结果、校验关联制品并发送 `AckTaskTerminal`；
  2. 编写端到端多进程自动化验收测试，启动独立三进程拓扑：
     - 进程 1：`nib server`（连接独立持久化 State Store、Pub/Sub 与本地或 VersityGW 对象存储）
     - 进程 2：`nib worker --id worker-1`（内置 `nib.demo.v1`）
     - 进程 3：`nib worker --id worker-2`（同构注册在线待命）
  3. **一步不落全自动断言第 7 章九步硬性验收剧本**：
     1. 独立 Go 示例客户端通过 `nib/client` 提交持续计算任务，**提交成功后客户端进程立即退出**；
     2. `worker-1` 获得租约并开始执行任务（`Attempt = 1`）；
     3. `worker-1` 完成第 1 次二阶段持久化检查点（`CheckpointSeq = 1`）；
     4. 外部驱动器对 `worker-1` 执行强制终止（`SIGKILL` / 平台等价强杀）；
     5. `nib` 自动检测 `worker-1` 失联并由 `worker-2` 自动接管同一个任务（`Attempt = 2`，分配新 `LeaseID`）；
     6. `worker-2` 精确从上次持久化的第 1 次检查点进度继续向后运行（断言零重复重头算）；
     7. 任务执行完成进入 `SUCCEEDED` 终态，全程只有唯一一份最终被采纳的结果（`TerminalReceipt`）；
     8. 校验集群注册表，所有租约、槽位与虚拟设备资源 100% 释放归零（`ClosedClaims` 生效，`PendingReleases` 为空）；
     9. **重启 `nib server` 进程**，再重新运行独立 Go 客户端查询该 `TaskID` 并发送 `AckTaskTerminal`，确认仍能精准读回完整终态结果与关联制品。
- **严禁触碰的禁区**：
  - 严禁启动 `sofa server`、严禁依赖 Git / HCL / LLM 凭证或外网访问；
  - 严禁用单进程内存模拟替代真实三进程（`nib server` + 2 个独立 `nib worker` 进程）与真实 `nib server` 重启；
  - 严禁在 `nib/examples/checkpoint_failover` 导入任何 `sofa/internal/...` 或 `golden`/`hcl`/`cty`。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Create | `nib/examples/checkpoint_failover/executor.go` | 纯计算二阶段检查点 `BuiltinExecutor`（`nib.demo.v1`） |
| Create | `nib/examples/checkpoint_failover/cmd/client/main.go` | 独立提交后立即退出 / 重启后查询并 `AckTaskTerminal` 的 Go 示例客户端 |
| Create | `nib/examples/checkpoint_failover/failover_e2e_test.go` | 三进程真实 `SIGKILL` 换机接管 + `nib server` 重启 9 步全自动验收测试 |
| Create | `nib/examples/checkpoint_failover/README.md` | 里程碑一键复现命令与 9 步验收说明 |

---

## 3. 核心契约与验收标准

1. `go test ./nib/examples/checkpoint_failover/... -v -count=1` 100% 稳定通过，9 步断言逐条打印并验证。
2. 进程重启后客户端仍可读回完整 `TerminalReceipt` 与制品内容；发送 `AckTaskTerminal` 后托管锁解锁且资源租约归零。
3. 门禁验收：`go run ./cmd/nibboundary ./nib/...`（`[NIB001]` + `[NIB002]`）与 `go run scripts/check-go-quality.go` 全绿。
