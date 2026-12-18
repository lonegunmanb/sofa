# 分片 251：删除 v1 过渡桥、收拢 `nibexecutor` 至 `nib/` 并启用 `[NIB003]` 独立拆仓硬门禁

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [stateless-plugin-and-verified-turn-gate-design.md](./stateless-plugin-and-verified-turn-gate-design.md)。
> **所属阶段**：阶段 E（收官全量迁移、彻底清理 v1 遗留与独立拆仓边界锁死）
> **前置依赖**：`249`、`250`。
> **工作量预算**：`C=3, B=2, L=3 (升级测试桩 + 清零 nib 对外层 sofa/pkg 的全部 17 处引用), S=2, G=0 => SWU=10`（上限 `<=12`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  在 4 个官方插件已全部切至 `nib.harness.v2` 后，一次性删除所有 v1 过渡兼容代码，清零 `nib/` 对外层 `sofa/pkg/...` 的最后两条依赖尾巴，并通过 `[NIB003]` 静态门禁将 `nib/` 与各插件的物理独立拆仓边界永久焊死：
  1. **升级全仓测试桩并彻底删除 v1 兼容桥**：
     - 将 `nib/harness/runtime/testdata/loopbackplugin/main.go`、`nib/sandbox/runtime/testdata/capprobeplugin/main.go`、`internal/sandbox/runtime/testdata/capprobeplugin/main.go` 以及 `nib/harness/runtime`、`nib/session`、`internal/{worker/runner,server,actor/run}` 中的 mock `Opener` 统一升级至 `nib/sdk/go` v2（显式声明 `ProtocolVersion: 2` 与测试 `BuiltinTools` 清单）；
     - **彻底删除** `nib/harness/runtime/v1_bridge.go` 及 `nib/session/gates.go` 中的 v1 空工具表回退分支，强制校验 `ProtocolVersion == 2`；删除已废弃的旧 `pkg/harnessplugin` 与 `proto/sofa/harness/v1`；
  2. **将 `pkg/nibexecutor/v1` 真身迁入 `nib/pkg/nibexecutor/v1`**：把 `proto/nib/executor/v1/executor.proto` 与生成的 `executor.pb.go` / `executor_grpc.pb.go` 迁入 `nib/proto/nib/executor/v1/` 与 `nib/pkg/nibexecutor/v1/`（`nib/worker/executor/process/*` 改引 `nib/pkg/nibexecutor/v1`，外层 `pkg/nibexecutor/v1` 仅留薄类型别名供 `sofa` 内部或外部示例平滑引用）；
  3. **启用 `[NIB003]` 静态门禁（`tools/linters/nibboundary/analyzer.go`）**：拦截 `nib/...`（含 `_test` 包）导入 `github.com/lonegunmanb/sofa/...` 下**除 `nib/...` 以外的任何包**（包括 `sofa/pkg/...`！），达成 `nib/` 树 100% 物理自包含！
- **严禁触碰的禁区**：
  - 严禁为任何 `nib/` 子包豁免 `[NIB003]`（铁律 2）；
  - 严禁保留任何隐藏的 v1 `ProtocolVersion == 1` 回退代码。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Move | `proto/nib/executor/v1/executor.proto` → `nib/proto/nib/executor/v1/executor.proto` | 执行器协议真源归位 `nib/proto/` |
| Create | `nib/pkg/nibexecutor/v1/executor.pb.go`、`executor_grpc.pb.go` | 执行器生成的 Go 桩归位 `nib/pkg/`；外层 `pkg/nibexecutor/v1` 改为薄别名转发 |
| Modify | `nib/worker/executor/process/convert.go`、`plugin.go`、`runtime.go`、`helper_test.go`、`runtime_test.go` | 切换导入至 `github.com/lonegunmanb/sofa/nib/pkg/nibexecutor/v1` |
| Modify | `nib/harness/runtime/testdata/loopbackplugin/main.go`、`nib/sandbox/runtime/testdata/capprobeplugin/main.go`、`internal/sandbox/runtime/testdata/capprobeplugin/main.go` | 全面升级测试插件二进制至 `nib/sdk/go` v2 |
| Delete | `nib/harness/runtime/v1_bridge.go`、`pkg/harnessplugin/plugin.go`、`proto/sofa/harness/v1/harness.proto` | 删除 v1 过渡桥与旧 `sofa` 侧 v1 插件协议包 |
| Modify | `nib/harness/runtime/client.go`、`utf8.go`、`bridge_test.go`、`client_test.go`、`client_fork_test.go`、`grpc_utf8_test.go` | 强制 `ProtocolVersion == 2` 并清零所有旧 `sofa/pkg/harnessplugin` 导入 |
| Modify | `nib/session/gates.go` 及 `internal/worker/runner/runner_test.go`、`internal/server/server_integration_test.go`、`internal/actor/run/run_integration_test.go` | 删除 v1 空清单回退，为测试 mock `Opener` 补齐标准 v2 `Capabilities` 构造器 |
| Modify | `tools/linters/nibboundary/analyzer.go`、`analyzer_test.go` | 新增 `[NIB003]` 禁止 `nib/...` 导入 `sofa/pkg/...` 等一切 `nib/` 树外同仓路径 |

---

## 3. 核心契约与验收标准

1. **`nib/` 100% 物理拆仓自包含验证**：
   - `go run ./cmd/nibboundary ./nib/...`（同时强制 `[NIB001]` + `[NIB002]` + `[NIB003]`）零告警；
   - `go list -f '{{join .Imports "\n"}}' ./nib/...` 中所有以 `github.com/lonegunmanb/sofa` 开头的导入 100% 落在 `github.com/lonegunmanb/sofa/nib/`（含 `nib/sdk/go`）之内！
2. **Go 插件 100% 零 `sofa` 依赖验证**：`plugins/sofa-harness-codex/go.mod` 与 `plugins/sofa-harness-copilot/go.mod` 均零 `github.com/lonegunmanb/sofa` 引用。
3. **质量门禁**：全仓 `SOFA_FULL_QUALITY=1 go run ./scripts/check-go-quality.go` 全绿。
