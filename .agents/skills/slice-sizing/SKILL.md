---
name: "slice-sizing"
description: "Quantitative effort estimation and split-gating (SWU: Slice Work Units) for sofa stage slice blueprints in docs/stage*/. Use when drafting, reviewing, auditing, or splitting slice specifications to prevent oversized slices before implementation."
---

# Slice Sizing — SWU 量化评估与拆分门禁

在 `sofa` 中，**文档字数**和**修改文件数**都不能反映真实开发量：一个只有 47 行、4 个文件的分片（如 `docs/stage13/212`）完全可能把 5 个独立子系统和数千行存量改造压成一行描述。

本 skill 提供一套 2 分钟内可算完的 **SWU（Slice Work Units）五维打分法** 与 **30 秒红旗速查**，用于在起草、评审或批量审计 `docs/stage*/` 分片文档时量化开发量级并执行硬拆分门禁。

---

## 1. 30 秒红旗速查（打分前先过一遍）

若一个分片文档命中以下**任意 2 条**，无需细算，大概率已超标，应直接进入拆分：

1. **“伪少文件”压缩味**：`精确修改文件清单` 中出现 `*.go` 通配符，或**单个文件行的修改范围里用顿号/逗号并列了 ≥ 3 个独立子系统**。
2. **标题双主体味**：标题或唯一目标用“与 / 及”同时绑定 **≥ 2 个独立执行体、Actor 或协议**（如 `sofa.worker.v1` 与 `sofa.merge.v1`、`RunActor` 与 `MergeActor`）。
3. **“存量职责承接”黑洞味**：用一两句话概括“承接 XX 节存量职责 / 全面切换”，但未盘点背后存量代码的非测试行数（LOC）。旧模块每 1500 行逻辑做一次新 SPI 适配，本身就是 1 个独立分片的体量。
4. **验收维度 ≥ 4 项正交行为**：第 3 节要求同时验证 4 种以上互不相关的核心机制。

---

## 2. SWU 五维量化打分法

总分公式：

```text
SWU = C + B + L + S + G
```

| 维度 | 统计口径 | 计分规则 |
| :--- | :--- | :--- |
| **C：独立能力点** (`Capabilities`) | 数第 1/2 节中**叶级**独立功能点（按顿号/分句拆开，不算大标题） | 每个 `+1`（健康值 `1–3`，红线 `≥ 6`） |
| **B：外部接口/SPI 边界** (`Boundaries`) | 数需要对接的独立 SPI、Actor RPC、Runtime 子能力、跨进程/双模式入口 | 每个 `+1`（健康值 `1–3`，红线 `≥ 5`） |
| **L：承接/改造存量体量** (`Legacy Surface`) | 统计文档涉及“承接/改造/替换”的目标包非测试代码总行数（LOC） | `< 500`=`0`；`500–1500`=`1`；`1500–4000`=`3`；`> 4000`=`6` |
| **S：状态机/异常恢复路径** (`State & Failure Modes`) | 数必须写单测覆盖的独立循环、围栏、重试、并发或恢复分支 | 每条 `+1`（健康值 `0–2`，红线 `≥ 4`） |
| **G：跨层/重门禁加权** (`Gate Multiplier`) | 是否涉及 `specgen`+TLA+（`verify-tla.sh`）、Proto 变更、双模式集成或跨进程 E2E | 单包纯逻辑 `+0`；跨层/重门禁 `+2` |

### 快速测量 `L`（存量非测试 Go 行数）

在评估涉及存量迁移/改造的分片时，**必须**先查目标包的实际非测试代码行数，禁止凭感觉估算：

```powershell
# PowerShell：统计指定目录下非测试 .go 文件总行数
Get-ChildItem -Recurse internal/worker/runner, internal/legacy/worker/daemon -Filter *.go |
  Where-Object { $_.Name -notlike '*_test.go' } |
  Get-Content | Measure-Object -Line
```

---

## 3. 分级阈值与硬门禁

| 级别 | SWU 区间 | 预估 Diff 体量 | 处理要求 |
| :---: | :---: | :--- | :--- |
| **S（理想）** | `≤ 8` | ~300–1000 LOC | 理想粒度，单 Worker 基本可一次通过 QC |
| **M（上限）** | `9 – 12` | ~1000–2000 LOC | 单分片可接受上限，需确认无隐蔽的 `L` 或 `*.go` 通配 |
| **L（高危）** | `13 – 17` | ~2000–3500 LOC | 极易触发上下文压缩与 QC 多轮返工，**建议拆为 2 片** |
| **XL（超标）** | `≥ 18` | > 3500 LOC | **禁止进入实现**，必须先拆分至每片 `SWU ≤ 12` |

### 强制写入分片头部的工作量预算栏

起草或修改分片文档时，在文档顶部元信息块（`前置依赖` 下方）附上预算栏：

```markdown
> **工作量预算**：`C=3, B=2, L=1 (≈900 LOC), S=2, G=0 => SWU=8`（上限 `<=12`；单文件行子能力 `<=2`；禁止 `*.go` 通配）
```

---

## 4. 标准拆分原则（当 `SWU > 12` 时）

拆分后的每个子分片必须保持**独立可编译、测试全绿、且 `SWU ≤ 12`**，按以下优先级切分：

1. **按执行体 / Actor 解耦**：绝不把两个独立执行器（如 `worker.v1` 与 `merge.v1`）或两个 Actor（如 `RunActor` 与 `MergeActor`）放在同一分片。
2. **先骨架闭环，后韧性/交互**：先做最小主链路（Payload 解析 + 隔离前缀 + 凭据注入 + 最小闭环），再分片叠加 Gatekeeper 循环、Human 挂起/留言排空、协作暂停、Sidecar/Watchdog 等独立能力。
3. **模型变更（TLA+）与业务编排解耦**：涉及 `contracts/actors/*_spec.go` + `scripts/verify-tla.sh` 的分片单独切出，不与大规模非模型 Actor 改造混在同一片。
4. **禁止遗留 `*.go` 通配清单**：拆分后每片 `精确修改文件清单` 必须精确到具体文件名（或明确的新增文件名），且单行描述不超过 2 个子能力。

---

## 5. 校准基准（`docs/stage13` 实测）

- **`docs/stage13/212`（`sofa.worker.v1` 与 `sofa.merge.v1`）**：
  - `C=9 + B=8 + L=6 + S=6 + G=2 = 31`（**XL，严重超标**，≈ 3–4 个标准分片）
  - 合理拆法示例：
    - `212a`：`sofa.worker.v1` 核心骨架（Payload、双维 `g{Gen}-a{Attempt}` 隔离、LLMProxy/SecretRefs、最小闭环）
    - `212b`：`sofa.worker.v1` 交互与韧性（Gatekeeper 修订循环、Checkpoint-and-Exit + `Decisions()` 排空、协作暂停）
    - `212c`：`sofa.worker.v1` Sidecar Ask / Quota / `StallWatchdog`
    - `212d`：`sofa.merge.v1` 执行器 + `cmd/sofa-executor` / `BuiltinExecutor` 双模式接入
- **`docs/stage13/213`（`RunActor` 与 `MergeActor` 切 `nib/client` 及 0 槽位 Trap）**：
  - `C=7 + B=4 + L=6 + S=5 + G=2 = 24`（**XL，超标**）
  - 合理拆法：按 `MergeActor`（含 TLA+）、`RunActor` 核心提交与 `AckTaskTerminal` 三步铁律、0 槽位 Webhook/Human Trap 收敛切为 3 片。

---

## 6. 批量审计输出格式

当用户要求审计整个 `docs/stageXX/` 目录的分片体量时，按以下表格输出，并对所有 `SWU > 12` 的分片给出具体拆分建议：

```markdown
| 分片 | C | B | L | S | G | SWU | 等级 | 红旗命中 | 建议动作 |
| :--- | :-: | :-: | :-: | :-: | :-: | :-: | :-: | :--- | :--- |
| 212 | 9 | 8 | 6 | 6 | 2 | **31** | XL | 压缩清单、双主体、存量黑洞、验收≥4 | 拆为 212a–212d |
```
