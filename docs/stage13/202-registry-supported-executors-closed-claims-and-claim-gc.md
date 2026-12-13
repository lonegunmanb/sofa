# 分片 202：`ProcessRegistryActor` `SupportedExecutors`、`ClosedClaims` 与 `ClaimLifecycleGC`

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [nib-standalone-scheduler-decoupling-design.md](./nib-standalone-scheduler-decoupling-design.md)。
> **所属阶段**：阶段 D（`TaskActor` 与 `Registry` 协议加固及分层形式化验证）
> **前置依赖**：`198`、`201`。

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. **一等能力字段 `SupportedExecutors`**：
     - 在 `RegisterReq` 与 `ProcessRecord` 中新增与 `AllowHostSandbox` 同级的一等字段 `SupportedExecutors []string`（去重排序规范化）；
     - 在 `ClaimReq` 中支持指定所需 `Executor string`，在调度拒绝漏斗 `PlacementRejections` 中单列 `UnsupportedExecutor int` 硬筛选维度（在资源扣账前剔除不支持该执行器的 Worker）；
  2. **`ClosedClaims` 三路径一致关闭协议 + `ClaimDeadline` 有界安全回收**（设计文档 4.2 节，对照 `nib/actor/registry/domain/logic.go:514-554`）：
     - 引入唯一申请键 `ClaimKey = (TaskID, Generation, Attempt, ClaimSeq)`，以及首次签发时固定的 `IssuedAt` 与 `ClaimDeadline`（默认 `MaxClaimLifetime = 2m`、`MaxClockSkew = 30s`、`ClosedClaimTTL = 10m`，满足 `ClosedClaimTTL > MaxClaimLifetime + 2*MaxClockSkew + SafetyMargin`）；
     - **三路径一致关闭（铁律 5）**：无论是 **① 正常租约用毕释放（`ReleaseFreed`）**、**② 排队取消（`ReleaseReservation`）**，还是 **③ 租约与排队项均尚未出现时的提前关闭（`ReleaseClosed`）**，`ProcessRegistryActor` 一律写入 `st.ClosedClaims[ClaimKey] = now` 并返回确认；
     - 任何抵达 `Registry` 的 `Claim(ClaimKey)` 只要命中 `st.ClosedClaims[ClaimKey]`，一律幂等拒绝（零资源分配）；
     - **严格隔离 RPC 在途有效期与排队等待时长（铁律 5）**：`ClaimDeadline` **仅**在 `Registry` 首次接纳一个此前未在册（既不在 `Leases` 也不在 `PendingQueue`）的陌生 `ClaimKey` 时校验；一旦合法进入 `PendingQueue` 排队等 GPU，无论等待多久均不受 `2m` 过期限制；
     - **有界安全回收**：仅当关闭时长超过 `ClosedClaimTTL`（`10m`）后后台才清理 `ClosedClaims[ClaimKey]`；
  3. **第二层有界回收形式化验证（`ClaimLifecycleGC`）**：
     - 新建 `contracts/actors/claim_gc_spec.go`，验证在 `ClosedClaimTTL > MaxClaimLifetime + 2*MaxClockSkew` 下，回收过期 `ClosedClaims` 绝不会使迟到或重传的 `Claim(ClaimKey)` 重新获得租约，且排队中在册请求不被误杀；
     - 更新 `contracts/actors/registry_spec.go`，通过 `sofa-spec-gen` 重新生成 `nib/actor/gen/registry`，保持既有 85,140 状态心跳/污点证明全绿并锁定 `proofs.lock.json`。
- **严禁触碰的禁区**：
  - 严禁手改 `nib/actor/gen/registry` 生成文件（铁律 11）；
  - 严禁在本片顺手实施阶段 F 的 256 槽位纯资源调度改革（留待 `210`）；
  - 严禁遗漏正常释放路径（`ReleaseFreed`）写入 `ClosedClaims`，也严禁在无时间栅栏下仅凭固定 TTL 回收 `ClosedClaims`；
  - 严禁在 `nib/actor/registry/domain` 中违反 `hookspurity` 或 `.golangci.yml`（`funlen <= 80`、`gocognit <= 30`）。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Modify | `nib/actor/registry/*.go`、`nib/actor/registry/domain/*.go` | 新增 `SupportedExecutors`、`UnsupportedExecutor`、`ClaimKey`/`ClaimDeadline`/`ClosedClaims` 三路径一致关闭与 `ClosedClaimTTL` 有界回收 |
| Modify | `contracts/actors/registry_spec.go` | 同步 `SupportedExecutors` 与 `ClosedClaims`/`ClaimDeadline` 模型定义 |
| Create | `contracts/actors/claim_gc_spec.go` | 第二层有界回收安全形式化模型（`ClaimLifecycleGC`） |
| Modify | `nib/actor/gen/registry/*`、`verification/tla/generated/*` | 通过 `sofa-spec-gen` 与 `scripts/verify-tla.sh` 重新生成并锁入 `proofs.lock.json` |
| Create/Modify | `nib/actor/registry/domain/*_test.go` | 覆盖三路径一致关闭、迟到 `Claim` 拒绝、长排队不误杀、`ClosedClaimTTL` 回收后拒收及 `SupportedExecutors` 筛选测试 |

---

## 3. 核心契约与验收标准

1. `ReleaseFreed`、`ReleaseReservation`、`ReleaseClosed` 三路径全部写入 `st.ClosedClaims[ClaimKey]`，且命中 `ClosedClaims` 的重放/迟到 `Claim` 100% 幂等拒绝。
2. 已进入 `PendingQueue` 的合法 `ClaimKey` 超过 `2m` 后仍正常排队并可获分配；未在册且超过 `ClaimDeadline` 的陌生 `ClaimKey` 被无状态拒绝。
3. `go run ./cmd/hookspurity ./nib/...` 零告警；`scripts/verify-tla.sh` 对 `ProcessRegistry`、`MergeRegistryCluster` 与 `ClaimLifecycleGC` 全部通过。
4. 门禁验收：`go test ./nib/actor/registry/... ./nib/actor/gen/registry/...` 与 `go run scripts/check-go-quality.go` 全绿。
