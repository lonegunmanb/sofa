# 分片 233：`nib/specgen` `runtime=memory` 后端、`discoverProbeChannel` 修复与 CI 规格自动发现对齐

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [stateless-plugin-and-verified-turn-gate-design.md](./stateless-plugin-and-verified-turn-gate-design.md)。
> **所属阶段**：阶段 A（`nib` 独立形式化工具链与独立 `nib.harness.v2` 协议基石）
> **前置依赖**：`232`。
> **工作量预算**：`C=3, B=2, L=2 (gen_go/gen_tla 局部扩展 + cmd/sofa-spec-gen 604 LOC), S=1, G=2 => SWU=10`（上限 `<=12`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  打通 `nib/specgen` 编译纯内存状态机的完整工具链，修复 `gen_tla.go` 数值型 `map` 探针误劫持缺陷，并同步本地与 GitHub Actions CI 门禁：
  1. **修复 `gen_tla.go` `discoverProbeChannel()` 缺陷**：移除 `nib/specgen/gen_tla.go:622-629` 在无 `*Nonce` 字段时盲目抓第一个数值型 `map` 当探针通道的回退循环（仅保留显式 `strings.HasSuffix(c.GoName, "Nonce")` 匹配，现有全部 Actor `.tla` 字节保持 100% 不变）；
  2. **实现 `runtime=memory` Go 代码生成后端**：在 `nib/specgen/{ir.go,parser.go,gen_go.go}` 支持头部属性 `runtime=actor|memory`（默认 `actor`）；当 `runtime=memory` 时生成零 Dapr 导入、基于 `nib/turnrt.Machine` 异步唤醒的 `<snake>_machine.gen.go` 与 `domain_iface.gen.go`；
  3. **统一 `nib/contracts/` 规格发现与 CI 门禁**：更新 `cmd/sofa-spec-gen/main.go`（`discoverContracts` 同时扫描 `contracts/actors` 与 `nib/contracts/turngate`、`nibModuleImports` 注入 `turnrt`、`scanGeneratedPackages` 覆盖 `nib/session/gen/<name>`）、`scripts/verify-tla.{sh,ps1}` 以及 `.github/workflows/formal-actor-specs.yml`（补充 `nib/contracts/**`、`nib/turnrt/**`、`nib/session/**` 触发路径、`hookspurity ./nib/...` 及 `go test -tags formal ./nib/specgen/...`）。
- **严禁触碰的禁区**：
  - 严禁改变任何既有 `contracts/actors/*.go` 生成的 Go 或 TLA+ 文本（`proofs.lock.json` 存量指纹必须零漂移）；
  - 严禁触碰 `nib/specgen/gen_compose.go` 的既有 3 个 Actor 组合模板。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Modify | `nib/specgen/gen_tla.go` | 删除 `discoverProbeChannel` 非 `*Nonce` 数值 `map` 回退劫持分支 |
| Modify | `nib/specgen/ir.go`、`nib/specgen/parser.go` | 解析 `//sofa:actor ... runtime=actor|memory` 指令（缺省 `actor`） |
| Modify | `nib/specgen/gen_go.go` | 新增 `runtime=memory` 渲染路径（输出 `<snake>_machine.gen.go`，对接 `nib/turnrt` 异步唤醒） |
| Create | `nib/specgen/gen_memory_machine_test.go` | 验证含数值 `map` 的 `runtime=memory` 规格生成的 Go 与 TLA+ 无探针劫持、无同步回环死锁 |
| Modify | `cmd/sofa-spec-gen/main.go` | `discoverContracts`、`nibModuleImports` 与 `scanGeneratedPackages` 支持 `nib/contracts/turngate` 与 `nib/session/gen` |
| Modify | `scripts/verify-tla.sh`、`scripts/verify-tla.ps1` | 自动聚合 `contracts/actors` 与 `nib/contracts/turngate` 规格并追加 `go test -tags formal ./nib/specgen/...` |
| Modify | `.github/workflows/formal-actor-specs.yml` | 同步 `paths`、`hookspurity ./nib/...`、自动发现/全规格校验参数与 `./nib/specgen/...` 负向测试 |

---

## 3. 核心契约与验收标准

1. **数值 `map` 零劫持验证**：在 `gen_memory_machine_test.go` 中声明含 `SlotStep map[string]int` 且不含 `*Nonce` 的规格，断言生成的 `.tla` 不含 `probes` 变量注入、不将该字段在静默归约时清零。
2. **存量锁 100% 零漂移与增量跳过验证**：运行默认增量模式 `./scripts/verify-tla.ps1`（或 `bash scripts/verify-tla.sh`，不带 `--force`），现有全部模型因 `artifact_sha256` 时序签名命中 `proofs.lock.json` 缓存直接输出 `SKIP (proofs.lock.json fingerprint matched)` 毫秒级通过。
3. **质量门禁**：所有新增函数 `funlen <= 80`、`gocognit <= 30`；`go test -race ./nib/specgen/... ./cmd/sofa-spec-gen/...`、`go run ./cmd/nibboundary ./nib/...` 与 `go run ./scripts/check-go-quality.go` 全绿。
