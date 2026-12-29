# 分片 301b：`nib/brand` 默认回退切向 `DefaultNib()` 与 `sofa` 全入口显式注入

> **上位规范**：执行本分片前必须通读 [nib-extraction-readiness-and-versioned-plugins-design.md](./nib-extraction-readiness-and-versioned-plugins-design.md)（§1、§2）。
> **所属阶段**：Stage 18 Track A（纯度终极清理第 2 片：Brand 默认值中立化）
> **前置依赖**：`301a`。
> **工作量预算**：`C=2 (brand.Config.WithDefaults 默认切向 DefaultNib / 全量 sofa 入口显式注入 DefaultSofa 并同步 deadcode-allowlist), B=2 (nib/brand 契约边界 + sofa 控制面/Worker 兼容边界), L=1 (≈300 LOC 精准入口审计与接线), S=2 (sofa server/worker/executor 既有 wire 回归测试 + r42/nib 零值默认校验), G=0 => SWU=7`（上限 `<=12`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：将 `nib/brand` 的默认回退策略从 `DefaultSofa()` 切换为 `DefaultNib()`，同时审计并补齐全部 `sofa` 入口的显式 `brand.DefaultSofa()` 注入，确保共享 `nib` 集群与 `r42` 默认零 `sofa` 前缀，而 `sofa` 既有 wire 100% 兼容：
  1. **`nib/brand/config.go` 默认策略切换**：
     - 将 `Config.WithDefaults()` 中空字段的默认填充从 `DefaultSofa()` 改为 `DefaultNib()`；
     - 保留 `DefaultSofa()` 供 `sofa` 显式调用；更新 `nib/brand/config_test.go` 断言零值 `Config{}.WithDefaults() == DefaultNib()`。
  2. **同步清理 `scripts/deadcode-allowlist.txt`**：
     - 因 `DefaultNib` 变为活跃可达符号，从 `scripts/deadcode-allowlist.txt` 移除过期的 `nib/brand/config.go DefaultNib` 条目，确保 `scripts/check-go-quality.go` 的 deadcode 检查不报 stale allowlist 错误。
  3. **审计并补齐全部 `sofa` 入口显式注入 `brand.DefaultSofa()`**：
     - 核查 `internal/cli/server_cmd.go`、`internal/cli/worker_cmd.go`、`internal/server/`、`internal/worker/runner/`、`cmd/sofa-executor/main.go`，对所有依赖 `brand.Config` 默认值的地方显式传入 `brand.DefaultSofa()`；
     - 新增回归单测验证 `sofa server`、`sofa worker` 与 `sofa-executor` 在新默认策略下仍保持 `sofa-pubsub`、`sofa.worker.events` 与 `/.sofa` 兼容。
- **严禁触碰的禁区**：
  - 严禁本片重命名 `nib/sandbox/runtime`、`nib/tool/runtime` 或 `nib/artifact` 的导出符号与兼容字面量（留给 `301c`，严格控制单片 SWU）。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Modify | `nib/brand/config.go` | `WithDefaults()` 默认回退改为 `DefaultNib()` |
| Modify | `nib/brand/config_test.go` | 更新零值默认断言为 `DefaultNib()` 并保留 `DefaultSofa()` 契约测试 |
| Modify | `scripts/deadcode-allowlist.txt` | 移除已变为可达的 `nib/brand/config.go DefaultNib` 过期豁免项 |
| Modify | `internal/cli/server_cmd.go` | 确保 `sofa server` 入口显式传入 `brand.DefaultSofa()` |
| Modify | `internal/cli/worker_cmd.go` | 确保 `sofa worker` 入口显式传入 `brand.DefaultSofa()` |
| Modify | `cmd/sofa-executor/main.go` | 确保 `sofa-executor` 显式使用 `brand.DefaultSofa()` |
| Create | `internal/cli/brand_compat_test.go` | 回归测试验证 `sofa` 入口保持 `sofa-pubsub`/`sofa.worker.events`/`/.sofa` 兼容 |

---

## 3. 实施要点与验收门禁

1. **零静默回归**：本片必须跑通 `internal/cli`、`internal/server`、`internal/worker` 与 `tests/integration` 以验证 `sofa` 没有任何路径因 `WithDefaults()` 变更而静默变成 `nib`。
2. **验收命令**：
   - `go test -race ./nib/brand/... ./internal/cli/... ./cmd/sofa-executor/...`
   - `go test -race ./tests/integration/... -run TestSofaDualMode`
   - `go run ./scripts/check-go-quality.go`
