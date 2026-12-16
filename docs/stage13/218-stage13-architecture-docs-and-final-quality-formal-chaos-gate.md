# 分片 218：Stage 13 架构索引文档更新与全仓最终总门禁验收

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [nib-standalone-scheduler-decoupling-design.md](./nib-standalone-scheduler-decoupling-design.md)。
> **所属阶段**：阶段 H（删除旧实现、全套混沌转绿与跨仓接入总验收）
> **前置依赖**：`217`。
> **工作量预算**：`C=2, B=1, L=0 (纯文档与既有门禁验收), S=0, G=2 => SWU=5`（上限 `<=12`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. 更新全仓架构文档与索引，确保人机协作者的单一真源与最新代码 100% 同步：
     - 更新 `AGENTS.md`：在 Sources of Truth 中登记 Stage 13（`docs/stage13/README.md`、`docs/stage13/nib-standalone-scheduler-decoupling-design.md` 与 `193`–`218`），更新 `[NIB002]` 门禁与双模式运行说明；
     - 更新 `nib/README.md`：完整记录独立 `nib server` / `nib worker` / `nib/client` 架构、`SupportedExecutors` + `ProcessExecutor` 插件开发接入指南、`SecretRefs` 安全约束、以及 `r42` 等外部 Go Module 的共享集群接入步骤；
     - 更新 `docs/stage13/README.md`：回填阶段 A–H 最终验收状态与实测门禁结果；
  2. 执行全仓最终总门禁验收，确认全部硬性门禁 100% 绿灯：
     - `go run scripts/check-go-quality.go`（含 `.golangci.yml` `funlen <= 80`、`gocognit <= 30`、`errorlint`/`nilerr`/`noctx`/`bodyclose`/`durationcheck`/`nolintlint`）；
     - `go run ./cmd/hookspurity ./nib/... ./internal/...`；
     - `go run ./cmd/nibboundary ./nib/...`（`[NIB001]` + `[NIB002]` 零告警）；
     - `scripts/verify-tla.sh`（全部单 Actor 与组合形式化模型及 `proofs.lock.json` 零漂移）；
     - 独立 `nib` 三进程 9 步里程碑测试（`nib/examples/checkpoint_failover`）；
     - 全套混沌故障注入套件（`tests/chaos`）与外部模块异构混部验收（`tests/external_module_acceptance`）。
- **严禁触碰的禁区**：
  - 严禁跳过上述任意一项最终门禁检查；
  - 严禁在收尾文档切片中引入未经测试验证的新功能代码。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Modify | `AGENTS.md` | 登记 Stage 13 蓝图索引、`[NIB002]` 门禁与 `nib` 独立工作面架构真源 |
| Modify | `nib/README.md` | 更新独立 `nib server`/`nib worker`/`nib/client`/`ProcessExecutor` 与外部模块接入指南 |
| Modify | `docs/stage13/README.md` | 标记 Stage 13 全部切片（`193`–`218`）交付验收基线 |

---

## 3. 核心契约与验收标准

1. `go run scripts/check-go-quality.go` 100% 绿灯。
2. `go run ./cmd/hookspurity ./nib/...` 与 `go run ./cmd/nibboundary ./nib/...`（`[NIB001]` + `[NIB002]`）零告警。
3. `scripts/verify-tla.sh` 全模型与 `verification/tla/generated/proofs.lock.json` 100% 校验通过。
4. `nib/examples/checkpoint_failover`、双模式 `sofa` 集成测试、全套 `tests/chaos` 混沌套件及 `tests/external_module_acceptance` 100% 绿灯。
