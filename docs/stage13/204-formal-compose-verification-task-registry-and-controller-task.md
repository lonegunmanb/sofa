# 分片 204：组合形式化验证（`TaskRegistryCluster` 与 `ControllerTask`）及反例回归

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [nib-standalone-scheduler-decoupling-design.md](./nib-standalone-scheduler-decoupling-design.md)。
> **所属阶段**：阶段 D（`TaskActor` 与 `Registry` 协议加固及分层形式化验证）
> **前置依赖**：`203`。

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  利用阶段 B（`198`）升级后的 `nib/specgen` 组合模型生成器，落地第五章规定的两套核心跨 Actor 组合形式化验证模型，全部通过 containerized `tlc2.TLC` 穷举校验并锁入 `verification/tla/generated/proofs.lock.json`：
  1. **`contracts/actors/task_registry_compose.go`（`TaskRegistryCluster`，分层一：无时钟确定性关闭模型）**：
     - 验证 `TaskActor` × `ProcessRegistryActor` 在消息乱序、重传、取消与换机交错下严格满足四条安全/活性性质：
       - ① 同一 `ClaimKey` 最多产生一份有效租约；
       - ② 已关闭 `ClaimKey` 永不复得租约；
       - ③ 未达（`ReleaseClosed`）、排队（`ReleaseReservation`）、已分配（`ReleaseFreed`）三态关闭语义完全一致；
       - ④ 取消任务最终零租约；
  2. **`contracts/actors/controller_task_compose.go`（`ControllerTask`，上下层提交与终态确认组合模型）**：
     - 在逻辑时间 12 动作基础上补齐 `CompleteTask`、`LoseCompletionNotice`、`AckTerminal`、`CollectAckedTerminal`（共 16 类动作）；
     - 穷举验证核心安全不变量：`NoResurrectionAfterCancel`（取消后绝不复活）与 `NoDuplicateExecutionOnReauthorization`（即使通知丢失 + 上层崩溃 + `SubmitDeadline` 到期，恢复后也绝不二次执行已完成任务，7 天超期判定 `RESULT_UNKNOWN`）；
  3. **负例/反例回归测试（Negative-Control Tests）**：
     - 分别构造“移除 `ClosedClaims` 正常释放写入导致迟到 `Claim` 复得租约”和“未保留 `TerminalReceipt` 导致 `ReauthorizeSubmit` 二次执行”两个受控反例测试，证明 TLC 能在数秒内精准抓出这两类协议漏洞；
  4. 更新 `.github/workflows/formal-actor-specs.yml`，将 `TaskActor`、`ClaimLifecycleGC`、`TaskRegistryCluster` 与 `ControllerTask` 纳入 CI 形式化回归门禁。
- **严禁触碰的禁区**：
  - 严禁通过缩减动作集或弱化不变量来“凑绿” TLC；
  - 严禁跳过 `proofs.lock.json` 校验或手动修改锁文件哈希。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Create | `contracts/actors/task_registry_compose.go` | 第一层无时钟 `ClosedClaims` 四性质组合模型 |
| Create | `contracts/actors/controller_task_compose.go` | 16 动作上下层提交、完成、丢通知、确认与回收组合模型 |
| Modify | `verification/tla/generated/*`、`verification/tla/generated/proofs.lock.json` | 由 `sofa-spec-gen` 与 `scripts/verify-tla.sh` 生成并锁定 SHA-256 指纹 |
| Create | `verification/tla/negative_control_stage13_test.go`（`//go:build formal`） | 迟到 `Claim` 与完成重授权两条负例反例回归测试 |
| Modify | `.github/workflows/formal-actor-specs.yml` | 登记新增模型路径至 CI 形式化门禁 |

---

## 3. 核心契约与验收标准

1. `scripts/verify-tla.sh` 全模型（`ProcessRegistry`、`MergeRegistryCluster`、`ClaimLifecycleGC`、`TaskActor`、`TaskRegistryCluster`、`ControllerTask`）100% 通过且 `proofs.lock.json` 校验无漂移。
2. 两条负例反例测试在 `//go:build formal` 下 100% 检出预期违例（证明形式化不变量非空洞）。
3. 门禁验收：`go run scripts/check-go-quality.go` 全绿。
