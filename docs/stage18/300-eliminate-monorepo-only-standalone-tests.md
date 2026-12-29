# 分片 300：清零 `verify-nib-standalone.go` 中的 16 个 `monorepoOnlyTests`

> **上位规范**：执行本分片前必须通读 [nib-extraction-readiness-and-versioned-plugins-design.md](./nib-extraction-readiness-and-versioned-plugins-design.md)（§2）。
> **所属阶段**：Stage 18 Track A（独立测试便携性清零片）
> **前置依赖**：`299b`。
> **工作量预算**：`C=4 (specgen tempmodule 动态模块根 / registry overlay 当前包路径 / harness verify 拆离 sofa 插件测试 / verify-nib-standalone 去跳过表与自测同步), B=1 (monorepo vs standalone 双布局测试边界), L=0 (零生产代码修改，仅测试与验证脚本), S=2 (离线 GOPROXY=off 全量 -race / Windows 路径兼容), G=2 (verify-nib-standalone.go 全量零跳过门禁) => SWU=9`（上限 `<=12`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：彻底消除 `scripts/verify-nib-standalone.go` 中 `monorepoOnlyTests` 列表里的全部测试跳过（注：`TestNibServerCLIRejectsLegacyBlobPrefixFlags` 已于 `299b` 提前适配），使独立 `module github.com/lonegunmanb/nib` 模式下全量 `go test -race ./...` **零跳过（0 skips）** 通过：
  1. **`nib/specgen`（13 个测试）**：
     - 修改 `nib/specgen/tempmodule_test.go`：将 `findSofaRepoRoot()` 改为向上查找最近的 `go.mod` 并动态解析其 `module <modPath>`（同时兼容 `github.com/lonegunmanb/sofa` 与 `github.com/lonegunmanb/nib`），在 `initTempGoModule` 中动态替换 `module <modPath>` 并把 `replace <modPath> => <root>` 及 `./sdk/go` 路径正确映射。
  2. **`nib/actor/registry`（1 个测试）**：
     - 修改 `nib/actor/registry/types_claim_projection_compile_test.go`：`loadRegistryWithOverlay` 直接使用 `filepath.Dir(file)` 作为 `packages.Config.Dir` 并加载 `"."`，将 probe overlay 放在当前包目录，消除对 `./nib/actor/registry` 相对路径的硬编码。
  3. **`nib/harness/verify`（1 个测试）**：
     - 拆分 `nib/harness/verify/all_plugins_verify_test.go`：将内置不依赖外部 `plugins/` 的 `nib-harness-echo` 验收测试留在 `nib/harness/verify/all_plugins_verify_test.go`（或重命名为 `echo_plugin_verify_test.go`）；将依赖父仓 `plugins/sofa-harness-{codex,claude,copilot,agy}` 的 4 个插件验证完整迁至 `tests/integration/sofa_harness_plugins_verify_test.go`（零覆盖损失）。
  4. **清零 `scripts/verify-nib-standalone.go` 跳过表并同步自测**：
     - 删除 `monorepoOnlyTests` 映射、`standaloneSkippedTestArgs` / `plan.skippedPackages` 分支，以及依赖旧跳过表的 `selfTestMonorepoOnlyClassification`、`selfTestMonorepoOnlyExecution` 自测（替换为“零跳过全包执行”自测断言）；
     - 验证独立 `nib` 仓中全部 Go 包（含 `./cmd/nib`）均以完整无跳过方式执行 `go test -race`。
- **严禁触碰的禁区**：
  - 严禁修改任何生产业务代码；
  - 严禁删减 4 个 `sofa-harness-*` 插件的验证断言（必须完整迁移至 `tests/integration/`）；
  - 严禁在独立测试中用 `t.Skip` 变相隐藏失败。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Modify | `nib/specgen/tempmodule_test.go` | 改造 `findSofaRepoRoot` 与 `initTempGoModule` 动态解析当前 `go.mod` 模块路径与 `sdk/go` replace |
| Modify | `nib/actor/registry/types_claim_projection_compile_test.go` | 改为基于当前包目录 `Dir: filepath.Dir(file)` 加载 `"."` overlay |
| Modify | `nib/harness/verify/all_plugins_verify_test.go` | 仅保留内置 `nib-harness-echo` 验收测试 |
| Create | `tests/integration/sofa_harness_plugins_verify_test.go` | 完整承接 `plugins/sofa-harness-{codex,claude,copilot,agy}` 4 插件验收测试 |
| Modify | `scripts/verify-nib-standalone.go` | 删除 `monorepoOnlyTests` 跳过表、跳过分支及旧自测，改为零跳过全包 `-race` |

---

## 3. 实施要点与验收门禁

1. **双布局一致性**：上述改动必须在 **当前 monorepo** 与 **`verify-nib-standalone.go` 临时独立仓** 下同时全绿通过。
2. **验收命令**：
   - `go test -race ./nib/specgen/... ./nib/actor/registry/... ./nib/server/... ./nib/harness/verify/...`
   - `go test -race ./tests/integration/... -run TestAllPluginsVerify`
   - `go run ./scripts/verify-nib-standalone.go -skip-web`
   - `go run ./scripts/check-go-quality.go`
