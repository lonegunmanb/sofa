# 分片 252：社区第三方插件开发指南、`-tags with_tla` 四大故障轨迹回归矩阵与五插件总验收

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [stateless-plugin-and-verified-turn-gate-design.md](./stateless-plugin-and-verified-turn-gate-design.md)。
> **所属阶段**：阶段 E（收官全量迁移、彻底清理 v1 遗留与独立拆仓边界锁死）
> **前置依赖**：`251`。
> **工作量预算**：`C=3, B=2, L=1 (≈900 LOC 文档与总验收测试), S=1, G=2 => SWU=9`（上限 `<=12`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  完成 Stage 14 全栈终极验证、真实 Go 运行轨迹与 `TurnGate.tla` 对齐校验，并发布面向独立开源生态的第三方插件权威开发指南：
  1. **四大生产时序故障 `-tags with_tla` 轨迹回归矩阵（`nib/session/turn_gate_regression_test.go`）**：在同一套件中完整重放 `#92`（工具漂移与子代理泄漏）、`#93`（双并发无 ID 乱序与 `ModifiedArgumentsJson` 偷占）、`#94`（双观察者先后不一致与只读缓存投毒）、`#97`（预检断链、跨管道抢跑与 80% 换脑）四大历史故障，开启 `-tags with_tla` 采集 `TurnGate` NDJSON 状态跃迁轨迹并逐帧核验满足 `TurnGate.tla` 全部安全性不变量；
  2. **五插件联合 `nib harness verify` 跨语言验收（`nib/harness/verify/all_plugins_verify_test.go`）**：统一验证 `codex`（Go）、`claude`（Python）、`copilot`（Go）、`agy`（Python）与 `nib-harness-echo`（TypeScript）全部通过 `nib/harness/verify`（对未预置本地 bundle / `node` / `uv` 的精简纯 Go 容器环境提供显式子测试环境探测与离线构建说明，绝不引入外网下载依赖或污染 `[NIB003]`）；
  3. **社区插件开发手册与全仓索引文档收口**：全面重写 `docs/harness-plugin-contract.md`（详解 `nib.harness.v2` 协议、**通俗易懂的社区插件“三条傻瓜铁律”**、Go / Python / TypeScript 三套 `nib/sdk/*` 50 行快速模板、`nib harness verify` 本地体检通关手册与独立仓库发布规范），同步更新 `nib/README.md` 与 `AGENTS.md`。
- **严禁触碰的禁区**：
  - `nib/harness/verify/all_plugins_verify_test.go` 位于 `nib/` 内，严禁导入任何 `sofa/internal/...`（必须遵守 `[NIB001]`–`[NIB003]`）；
  - 最终提交必须保证 `verification/tla/generated/proofs.lock.json` 与全仓生成代码零漂移。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Create | `nib/session/turn_gate_regression_test.go` | 四大历史时序故障端到端免疫断言与 `-tags with_tla` 状态轨迹不变量校验 |
| Create | `nib/harness/verify/all_plugins_verify_test.go` | 五插件（Go/Python/TS）跨语言 `nib/harness/verify` 联合验收与离线容器环境护栏 |
| Modify | `docs/harness-plugin-contract.md` | 全面升级至 `nib.harness.v2`：社区三条铁律、三语独立 SDK 模板、`nib harness verify` 指南与独立建仓规范 |
| Modify | `nib/README.md` | 登记 Stage 14（`232`–`252`）、`[NIB003]` 物理拆仓边界、`TurnGate` 形式化锁与 `nib/sdk/*` 目录真源 |
| Modify | `AGENTS.md` | 同步 Stage 14 蓝图索引、`nib.harness.v2` 与 `[NIB003]` 工作区规范 |

---

## 3. 核心契约与验收标准

1. **文档零门槛可读性**：`docs/harness-plugin-contract.md` 以专门章节用零行话白话列出**社区插件作者“三条不许做铁律”**与 Go/Python/TS 复制即用最小模板，确保不具备 TLA+ 背景的外部开发者照做并通过 `nib harness verify` 即可天然获得 `TurnGate` 的数学级时序保障。
2. **全仓终极总门禁 100% 全绿（严格遵守现行时序签名增量验证，不无脑全量重跑 TLC）**：
   - `./scripts/verify-tla.ps1`（或 `bash scripts/verify-tla.sh`，默认 `--check-lock` 增量模式）：核验全部 Actor + `TurnGate` 重生成时序签名（`artifact_sha256`）与 `proofs.lock.json` 缓存 100% 一致并命中 `SKIP`（仅在规格时序实际变更时才对变更模型重跑 TLC 证明）；
   - `go run ./cmd/hookspurity ./internal/... ./nib/...` 与 `go run ./cmd/nibboundary ./nib/...`（`[NIB001]` + `[NIB002]` + `[NIB003]`）：零告警；
   - `go test -tags with_tla -race ./nib/session/... -run TestTurnGateRegression`：全绿；
   - Python（`nib/sdk/python`、`claude`、`agy`）`uv run pytest` 与 TypeScript（`nib/sdk/typescript`）`npm test`：全绿；
   - `SOFA_FULL_QUALITY=1 go run ./scripts/check-go-quality.go`：全仓 Go + 独立子模块编译、lint 与测试一次全绿。
