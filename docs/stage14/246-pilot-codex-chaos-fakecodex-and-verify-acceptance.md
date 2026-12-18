# 分片 246：打样验收一 — `sofa-harness-codex` `fakecodex` 混沌扩展、Issue `#97` 三事故回归与 `nib harness verify` 通关

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [stateless-plugin-and-verified-turn-gate-design.md](./stateless-plugin-and-verified-turn-gate-design.md)。
> **所属阶段**：阶段 D（首批打样迁移 — `codex` 与 `claude` 独立化无状态改造）
> **前置依赖**：`245`。
> **工作量预算**：`C=2, B=2, L=1 (fakecodex 664 LOC), S=1, G=2 => SWU=8`（上限 `<=12`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  对完成无状态化改造的 `sofa-harness-codex` 执行真跨进程黑盒混沌体检与 Issue `#97` 三大生产事故全链路验收：
  1. **升级 `fakecodex` 测试二进制**：支持 `app-server` stdout JSON-RPC 栅栏响应（包括标准 `-32601` 未知方法快速回包验证）、主线程与子线程 `item/started` 混合输出、以及模拟 `apply_patch` 预检失败（触发 `PreToolUse` 后既不发 `item/started` 也不发 `PostToolUse`，直接进入下一轮 `item/started(reasoning)` 并调用屏障宿主工具）；
  2. **端到端联调 `TurnGate` + `nib harness verify` 全绿**：编写集成测试将 `sofa-harness-codex` 接入真实 `nib/session.Runner`（挂载 `TurnGate`）重放 `#97` 事故 A（80% 换脑一次 `sofa_checkpoint` 即旋转）、事故 B（QC `read_only` 预检拒止后 `sofa_qc_submit_verdict` 零卡死）、事故 C（`item/completed` 滞留 stdout 管道时 `sofa_complete_work` 经三段式 `Flush` 零误拒），并直接跑通 `nib/harness/verify` 阶段一 + 阶段二全套 4 大剧本！
- **严禁触碰的禁区**：
  - 严禁为通过测试而在 `codex` 插件中加回任何 `time.Sleep` 或本地工具缓存（铁律 6、铁律 8）。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Modify | `plugins/sofa-harness-codex/scripts/testdata/fakecodex/main.go`、`mcpturn.go` | 支持 stdout 栅栏回包、`apply_patch` 预检断链剧本与同批双并发工具调用剧本 |
| Create | `plugins/sofa-harness-codex/internal/server/verify_conformance_test.go` | 编译真实插件 + `fakecodex` 对接本地假 OpenAI Responses SSE，跑通 `nib/harness/verify` 全套两阶段体检 |
| Modify | `internal/worker/runner/codex_plugin_integration_test.go` | 对齐 v2 协议并补充 `#97` 三大生产事故在 `WorkerRunner` 层的回归断言 |

---

## 3. 核心契约与验收标准

1. **`nib harness verify` 四剧本全绿**：`verify_conformance_test.go` 驱动编译出的 `sofa-harness-codex` 二进制跑完 `nib/harness/verify`（握手工具表审计 + 并发双调用 + 预检断链紧接屏障 HostTool `Flush` + `read_only` 陌生工具默认拒绝 + `AbortTurn`），全部 `PASS`。
2. **质量门禁**：在 `plugins/sofa-harness-codex` 与仓库根目录运行 `go test -race ./...` 及 `go run ./scripts/check-go-quality.go` 全绿。
