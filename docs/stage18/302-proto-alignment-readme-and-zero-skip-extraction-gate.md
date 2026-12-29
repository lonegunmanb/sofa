# 分片 302：Proto `go_package` 拆仓对齐、`nib/README.md` 刷新与一键切仓总门禁

> **上位规范**：执行本分片前必须通读 [nib-extraction-readiness-and-versioned-plugins-design.md](./nib-extraction-readiness-and-versioned-plugins-design.md)（§1–§2）。
> **所属阶段**：Stage 18 Track A（Track A 收官片：一键拆仓就绪总验收，**不实际拆仓**）
> **前置依赖**：`300`、`301c`。
> **工作量预算**：`C=3 (Proto go_package 对齐与重写校验 / nib/README.md 全面更新为共享集群指南 / verify-nib-standalone.go 纳入 cmd/nib 与 proto 校验), B=1 (独立 Go Module 拆仓验证边界), L=0 (仅 proto 选项、脚本与文档，零业务生产逻辑变动), S=1 (离线 GOPROXY=off 全量零跳过拆仓验收), G=2 (全量 standalone + WebUI + arch + nibboundary 总门禁) => SWU=7`（上限 `<=12`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：完成 Track A 最后的机械收尾，使 `nib/` 达到“随时可一键切出，切出后 `sofa` 仅需改 `go.mod` 与 import 路径”的验证态（**本片不实际拆仓**）：
  1. **Proto `go_package` 对齐**：
     - 修正 `nib/sdk/typescript/proto/nib/harness/v2/harness.proto` 的 `option go_package` 与 `nib/proto/nib/harness/v2/harness.proto` 保持一致（`"github.com/lonegunmanb/nib/sdk/go/harnessv2;harnessv2"`）；
     - 在 `scripts/verify-nib-standalone.go` 中同步将临时独立仓里的 `proto/nib/executor/v1/executor.proto` `go_package` 重写为 `"github.com/lonegunmanb/nib/pkg/nibexecutor/v1;nibexecutorv1"`，并断言独立仓全部 `.proto` 文件不含 `sofa/` 路径。
  2. **强化 `scripts/verify-nib-standalone.go`**：
     - 显式执行 `go build ./cmd/nib` 验收独立可执行二进制；
     - 验证无 `monorepoOnlyTests` 跳过表（全包零跳过）；
     - 在成功输出中打印清晰的“一键切仓发布检查清单”（含 `sdk/go/vX.Y.Z` 嵌套子模块 tag 发布顺序）。
  3. **刷新 `nib/README.md`**：
     - 替换已过时的 Stage 14 包名（`nib/actor/node`、`nib/actor/run`、`nib/plan`、`nib/examples/minimal_domain`）及旧 CLI 命令 `go run ./cmd/nib harness verify <plugin>`（更新为 `./nib/cmd/nib`）；
     - 补充 **共享 `nib` 集群接入指南**（先起 `nib server` + `nib worker`，`sofa` 与 `r42` 如何通过 `--executor-plugin`、`--host-helper-plugin`、Namespace 鉴权与 `brand.DefaultNib()` 共享同一集群）。
- **严禁触碰的禁区**：
  - **严禁执行物理拆仓**（保留 `nib/` 在当前仓库，不动根 `go.mod` 的 `module github.com/lonegunmanb/sofa`）；
  - 严禁修改任何 Actor 状态机或 TLA+ 规约。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Modify | `nib/sdk/typescript/proto/nib/harness/v2/harness.proto` | 对齐 `option go_package` 为 `github.com/lonegunmanb/nib/sdk/go/harnessv2;harnessv2` |
| Modify | `scripts/verify-nib-standalone.go` | `.proto` `go_package` 临时重写与零 `sofa/` 校验、`go build ./cmd/nib` 验收、零跳过断言 |
| Modify | `nib/README.md` | 更新包分层图、CLI 路径、SPI 表、共享 `nib` 集群（`sofa` + `r42`）接入指南与一键拆仓清单 |

---

## 3. 实施要点与验收门禁

1. **Track A 终验收命令（全部通过即达成“一键拆仓零阻塞就绪”）**：
   - `go run ./cmd/nibboundary ./nib/...`
   - `go run ./cmd/hookspurity ./internal/... ./nib/...`
   - `go test -race ./tests/arch/... -v -run TestStage17NibPurity`
   - `go run ./scripts/verify-nib-standalone.go`
   - `go run ./scripts/check-go-quality.go`
