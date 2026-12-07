# 分片 126：`internal/specgen` TLA+ 生成器、零 ABA 归约、容器化 TLC 执行器与负向对照门禁

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [model-driven-actor-codegen-design.md](./model-driven-actor-codegen-design.md) §1.1、§3.3、§5。
> **前置依赖**：`124`（`specgen.ActorSpecIR`）。

---

## 1. 目标与严格边界

本分片完成单 Actor 形式化验证闭环：
1. **`internal/specgen/gen_tla.go`**：从 `ActorSpecIR` 生成标准 `<Module>.tla` 与 `<Module>.cfg`，精确建模**显式 `sf_wake` 唤醒位**、**队首有序消费型 `outbox` / `network`**、**有界 `range` 函数推导**以及**联合环境集合判空的零 ABA 世代归约**。
2. **仓库根自适应容器化 TLC 执行器与入库指纹增量引擎（`internal/tlcrunner`）**：通过向上查找 `go.mod` 解析仓库根绝对路径，挂载 `<repoRoot>/tools/tla/tla2tools.jar` 至 `eclipse-temurin:21-jre-alpine` 的 `/opt/tla/tla2tools.jar:ro` 运行 `tlc2.TLC`；内置确定性跨平台指纹账本 **`verification/tla/generated/proofs.lock.json`** 管理（支持 `--update-lock` 本地增量盖章入库、`--check-lock --base-ref` CI 差量防伪重验与 `--force` 全量强制重验）。
3. **必做负向对照测试（Negative Control）**：证明漏写世代守卫或漏写 `s.WakeSelf` 的坏规格生成的 `.tla` 必定被 TLC 抓出反例并以非零退出码拦截！

---

## 2. 精确文件清单

| 操作 | 相对路径 | 包名 | 职责说明 |
| :---: | :--- | :--- | :--- |
| Create | `internal/specgen/gen_tla.go` | `specgen` | 从 `ActorSpecIR` 生成 `<Module>.tla` 与 `<Module>.cfg` |
| Create | `internal/specgen/gen_tla_test.go` | `specgen_test` | Tier 1 纯 Go 单测：校验 `sf_wake`、消费型 `network`、函数推导 `range`、零 ABA 归约算子与 `WF_vars` |
| Create | `internal/tlcrunner/runner.go` | `tlcrunner` | 向上查找 `go.mod` 定位仓库根，调用 `podman`/`docker` 执行容器化 `tlc2.TLC` |
| Create | `internal/tlcrunner/smart.go` | `tlcrunner` | `proofs.lock.json` 读写（LF 归一化 SHA-256、零时间戳排序序列化）、Actor 交互依赖图推导与 `--update-lock` / `--check-lock --base-ref` 智能增量调度 |
| Create | `internal/tlcrunner/smart_test.go` | `tlcrunner_test` | Tier 1 纯 Go 单测（注入假 TLC 执行器）：验证 CRLF/LF 指纹一致、命中缓存 `0` 调用跳过、单 Actor 变更自动波及关联 `compose` 模型、篡改锁文件拦截 |
| Create | `internal/specgen/formal_negative_control_test.go` | `specgen_test` | **首行 `//go:build formal`**：正例通过 + 漏世代守卫 Safety 负向对照 + 漏 `WakeSelf` Liveness 负向对照 |
| Create | `scripts/fetch-tla2tools.ps1`、`scripts/fetch-tla2tools.sh` | 脚本 | 下载并校验固定版本 `tools/tla/tla2tools.jar` SHA-256 |
| Create | `scripts/verify-tla.ps1`、`scripts/verify-tla.sh` | 脚本 | 一键容器化 TLC 检验入口 |
| Modify | `cmd/sofa-spec-gen/main.go`、`.gitignore` | — | 接入 `--tla-out <prefix>` 与 `--verify`（`--update-lock` / `--check-lock` / `--base-ref` / `--force`）；`.gitignore` 加入 `tools/tla/*.jar`（注意：**绝不可忽略 `verification/tla/generated/proofs.lock.json`，该指纹账本必须入库 Git！**） |

---

## 3. 保姆级 TLA+ 生成细则（彻底堵死假阳性与语法坑！）

### 3.1 显式 `sf_<act>_wake` 唤醒建模（堵死漏写 `WakeSelf` 假阳性！）

对每个 `s.SingleFlight()` 动作 `<act>`，顶层生成三个变量：`sf_<act>_pc`（初值 `"IDLE"`）、`sf_<act>_wake`（初值 `FALSE`）与跨阶段绑定主键 `sf_<act>_arg`：
1. 任意动作调用 `s.WakeSelf("<Act>", ...)` 时：在 TLA+ 中生成 `sf_<act>_wake' = TRUE`（其他未调 `WakeSelf` 的动作归入 `UNCHANGED sf_<act>_wake`）；
2. **`Stage 0` 启动前置条件（严禁无条件从 `"IDLE"` 凭空自启！）**：
   ```tla
   /\ sf_try_dispatch_pc = "IDLE"
   /\ (sf_try_dispatch_wake = TRUE \/ (\E r \in reminders : r.name = "merge-slot-retry"))
   /\ <Require_tla>
   /\ sf_try_dispatch_wake' = FALSE
   /\ sf_try_dispatch_pc' = "WAIT_1"
   ```
   如此一来，一旦规格在放弃当前队首时漏写了 `s.WakeSelf` 且无重试 Reminder，TLC 会立刻抓出队列非空却永远无法进入 `Stage 0` 的活性反例！

### 3.2 队首有序消费型 `outbox` 与 `network`（严禁只增不减集合使不变量恒真！）

为忠实复刻 `actorrt` 的 **“队首未 `AckOutbox` 绝不发第 2 条 + 消息消费后离网”** 语义：
1. **`PublishHeadOutbox`**：仅当 `Len(outbox) > 0` 且 `Head(outbox) \notin network` 时，将队首 `Head(outbox)` 拷贝加入集合 `network`（`network' = network \cup {Head(outbox)}`，**注意此时 `outbox` 保持 `UNCHANGED`，队首仍在 `outbox[1]` 等待结算！**）；
2. **`SettleNetworkMsg(m)`**（单组件下模拟下游消费并回调 `AckOutbox`，联合模式下由下游处理触发）：
   - 前置：`m \in network`；
   - 更新：**从 `network` 移除已消费消息** `network' = network \ {m}`，且若 `Len(outbox) > 0 /\ Head(outbox) = m` 则弹出队首 `outbox' = Tail(outbox)`！（另保留一条幂等重投动作模拟 `PublishHeadOutbox` 在 `AckRetryableError` 下重发队首，确保 `network` 中仅驻留当前真正在途未消费的报文！）

### 3.3 有界 `for ... range` 的确定性 TLA+ 翻译模板（严禁生成恒假合取 `EXCEPT`！）

> **[!CAUTION] 致命大坑警告**：
> 绝对禁止把 `for k, v := range ctrl.LeaseWorker { if v == w { MapSet(&ctrl.LeaseWorker, k, "none") } }` 翻译成 `\A k \in Leases : state' = [state EXCEPT !.lease_worker[k] = ...]`！在 TLA+ 中当 `Leases` 含 2 个元素且均需修改时，该合取式要求同一个 `state'` 同时等于两个不同记录，恒为 `FALSE`，会导致死机驱逐分支静默变成死代码！

**必须按以下两条确定性函数/递归推导模板生成**：
1. **循环内修改 `ctrl.<MapField>`**：合并为单条 TLA+ 函数推导表达式放入外层单次 `EXCEPT`：
   ```tla
   !.lease_worker = [k \in Leases |-> IF state.lease_worker[k] = w THEN "none" ELSE state.lease_worker[k]]
   ```
2. **循环内过滤 `ctrl.<SeqField>` 或追加 `s.Emit`**：在模块顶部生成辅助递归算子（基于预定义的模型集固定有序序列 `OrderedLeases == <<l1, l2>>`），将批量 `Emit` 折叠拼接为 `outbox' = outbox \o EmittedForDeadWorker(state, w)`！

### 3.4 联合环境集合判空的零 ABA 世代归约（仅在 `gen_tla.go` 合成！）

针对标记了 `//tla:bound` 的单调递增 `uint64` 世代字段（如 `probe_nonce`、`drain_epoch`、`latest_epoch`）：
1. **探测信道 `probes` 建模**：
   - 派发探测时向 `probes` 加入 `[worker |-> w, nonce |-> nextNonce]`，并施加在途防重上界 `Cardinality({p \in probes : p.worker = w}) < MaxInFlightProbes`（默认 `MaxInFlightProbes = 1`，对齐生产 `ProbeDispatchedAt` 宽限期，且令 `MaxNonce = MaxInFlightProbes + 2 = 3`）；
   - `OnReportProbeResults` 触发时**从 `probes` 中消费移除该探测包** `probes' = probes \ {p}`！
   - 当 `w` 已经处于 `"HEALTHY"` 且 `~(\E p \in probes : p.worker = w)` 时，`OnHeartbeat` 在 TLA+ 中保持 `probe_nonce[w]` 不变（无需空转递增）。
2. **环境静默点归零包装算子 `CanonicalizeState(nextState, nextProbes, nextReminders)`**：
   - 在每个动作计算出 `rawState'`、`nextProbes`、`nextReminders` 后，统一令 `state' = CanonicalizeState(rawState', nextProbes, nextReminders)`：
     - 仅当 `rawState'.worker_status[w] \in {"NONE", "HEALTHY"} /\ ~(\E p \in nextProbes : p.worker = w)` 时，将 `probe_nonce[w]` 归约为 `0`；
     - 仅当 `rawState'.drain_phase = "IDLE" /\ ~(\E r \in nextReminders : r.name = "drain-ttl")` 时，将 `drain_epoch` 归约为 `0`。
   - 由于归零瞬间 `nextProbes` / `nextReminders` 中**不存在任何引用旧编号的报文**，数学上 **100% 零伪 ABA、零 `TypeOK` 越界、且有限图上活性 `~>` 完备可证**！

### 3.5 `internal/tlcrunner/runner.go` 与 `smart.go`（仓库根定位 + 入库指纹智能增量引擎）

1. **仓库根绝对路径解析**：
   ```go
   func FindRepoRoot() (string, error) // 从 os.Getwd() 逐级向上查找包含 go.mod 的目录并转为 filepath.Abs
   ```
   统一将 `<repoRoot>/tools/tla/tla2tools.jar` 只读挂载到容器内固定路径 **`/opt/tla/tla2tools.jar:ro`**，在根目录或任意子包执行 `go test -tags formal` 均 100% 正常工作。
2. **跨平台确定性模型指纹计算（防 Windows CRLF vs Linux LF 哈希不一致大坑！）**：
   ```go
   func ComputeModelArtifactSHA256(tlaBytes, cfgBytes []byte) string {
       normTLA := bytes.ReplaceAll(tlaBytes, []byte("\r\n"), []byte("\n"))
       normCFG := bytes.ReplaceAll(cfgBytes, []byte("\r\n"), []byte("\n"))
       h := sha256.New()
       h.Write(normTLA)
       h.Write([]byte("\n---CFG---\n"))
       h.Write(normCFG)
       return hex.EncodeToString(h.Sum(nil))
   }
   ```
   - `verification/tla/generated/proofs.lock.json` 结构严格遵循 [model-driven-actor-codegen-design.md](./model-driven-actor-codegen-design.md) §5.2：`models` 按模型名称典序排列，**严禁记录 `verified_at` 时间戳或耗时等易变字段**，确保重复运行无变更时 `git status` 100% 干净。
3. **智能增量判定规则 `SelectAffectedModels`（自动锁定“变更 Actor + 关联交互协议”）**：
   - 扫描 `contracts/actors/*.go` 构建 `Actor -> Models` 反向索引：单兵模型登记其归属 `[ActorA]`，`//sofa:compose` 联合模型登记其引用的全部 `[ActorA, ActorB, ...]`。
   - **重生成先验检查**：先在内存（或写盘）重跑全部规格的双端生成，若 `--check-lock` 模式下发现 `.gen.go`、`.tla` 或 `.cfg` 与工作区文件存在差异，立即报错阻断（彻底封死“手改 `.gen.go` 改变线上行为却逃避形式化验证”的漏洞！）。
   - 满足以下任一条件的模型标记为 `NEEDS_VERIFY`（其余全部打印 `SKIP (proofs.lock.json fingerprint matched)` 并 0 秒跳过容器启动）：
     1. `--force` 为 `true`；
     2. `proofs.lock.json` 不存在、`tla2tools_sha256` 变更、模型未记录、或当前 `ComputeModelArtifactSHA256` 与 `proofs.lock.json` 中记录的 `artifact_sha256` 不一致；
     3. 传入了 `--base-ref <gitRef>`（如 CI 传入 `origin/main`）：通过 `git show <gitRef>:verification/tla/generated/proofs.lock.json` 读取基线账本，凡相较基线新增或 `artifact_sha256` 发生变化的模型，**以及本次 `git diff --name-only <gitRef>...HEAD` 中触碰了 `contracts/actors/<x>_spec.go` 或 `internal/actor/<x>/*.gen.go` 所属 Actor 在交互依赖图中的所有关联单兵与 `compose` 协议模型**，一律纳入 `NEEDS_VERIFY` 在 CI 上真实重跑 TLC 复核！
   - 当 `--update-lock` 开启且所有 `NEEDS_VERIFY` 模型均以 `ExitCode == 0` 通过 TLC 后，原子更新 `proofs.lock.json` 落盘供 Git 提交入库。

---

## 4. 必测 TDD 用例与验收门禁命令

1. **Tier 1 纯 Go 单测（`gen_tla_test.go` 与 `tlcrunner/smart_test.go`）**：
   - `TestGenTLA_ExplicitWakeSelfAndConsumingNetwork`：验证 `Stage 0` 包含 `sf_*_wake = TRUE` 前置条件，`SettleNetworkMsg` 执行 `network \ {m}`；
   - `TestGenTLA_BoundedRangeUsesFunctionComprehensionNeverQuantifiedExcept`：断言生成的 `.tla` 使用 `[k \in ... |-> IF ...]` 且不包含 `\A` 包裹 `state'`；
   - `TestGenTLA_CanonicalizeStateGuardsOnEmptyProbesAndReminders`：验证归零条件显式包含 `~(\E p \in nextProbes ...)`；
   - **`TestSmartRunner_CRLFNormalizedFingerprintAndAffectedGraph`**（在 `internal/tlcrunner/smart_test.go`）：① 验证同一 `.tla`/`.cfg` 用 `\r\n` 与 `\n` 算出的 `artifact_sha256` 100% 相等；② 构造 `A`、`B` 单兵模型与 `ABCluster` 联合模型并写入初始 `proofs.lock.json`：当未改任何规格（仅改 `domain/` 内部）时断言调用假 TLC 次数为 `0`；当修改 `A` 的状态机规格时，断言**精确只触发 `A` 与 `ABCluster` 两次 TLC 调用，且 `B` 单兵模型被自动跳过**；当 `--check-lock` 下只改 `.tla` 未更新 `proofs.lock.json` 时立即报错拦截！
2. **Formal 容器化 TLC 检验单测（`formal_negative_control_test.go`，`//go:build formal`）**：
   - `TestFormal_PositiveSpecPassesSafetyAndLiveness`：`ExitCode == 0`；
   - **`TestFormal_NegativeControlMissingEpochGuardCaughtByTLC`**：删掉 `rem.Epoch == ctrl.Epoch` → 断言 TLC `ExitCode != 0` 报 Invariant 违例；
   - **`TestFormal_NegativeControlMissingWakeSelfCaughtByTLC`**：删掉回退分支的 `s.WakeSelf` 并带队列非空必推进活性断言 → 断言 TLC `ExitCode != 0` 抓出活性饥饿死锁！

```powershell
gofmt -w ./internal/specgen ./internal/tlcrunner ./cmd/sofa-spec-gen
go vet ./internal/specgen/... ./internal/tlcrunner/... ./cmd/sofa-spec-gen/...
go test -v ./internal/specgen/... ./internal/tlcrunner/... ./cmd/sofa-spec-gen/... -count=1
go test ./... -count=1

# 容器化形式化验证门禁
powershell -ExecutionPolicy Bypass -File ./scripts/fetch-tla2tools.ps1
go test -v -tags formal ./internal/specgen/... -count=1
```
