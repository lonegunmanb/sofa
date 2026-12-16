# 分片 224：HCL `context_window`、`auto_compact_token_limit` 与 `read_only_call_cap` 配置属性及 `planner`/`applyeval`/`diverge` 对齐

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [anti-amnesia-and-read-loop-design.md](./anti-amnesia-and-read-loop-design.md)（第 2.2 与 4.2 节）。
> **前置依赖**：无（纯 HCL Schema / Plan / ApplyEval / Diverge 层，可与 `219`–`223` 并行）。
> **工作量预算**：`C=2, B=2, L=3 (≈2.8k LOC schema+applyeval+diverge), S=1, G=0 => SWU=8`（上限 `<=12`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  在 `worker`（含 `dynamic_worker`、`serialized_worker` 元素模板）与 `qc` HCL 块上新增可选的上下文窗口与只读预算属性，并贯穿 `planner`、`applyeval` 与 `diverge` 导出全链路：
  1. `worker` 块新增三个可选正整数属性（默认 `0` 表示未显式覆盖，使用运行时默认策略）：
     - `context_window`（`int64 > 0`）：当前会话模型的物理上下文窗口 Token 数（例如 `128000`）；
     - `auto_compact_token_limit`（`int64 > 0`）：显式自动压缩触发阈值 Token 数（同时配置时必须校验 `auto_compact_token_limit <= context_window`）；
     - `read_only_call_cap`（`int > 0`）：可写 Work 阶段单快照封顶只读探索额度（未设置或 `0` 时运行时取默认 `35`）；
  2. `qc` 块新增两个可选正整数属性：`context_window` 与 `auto_compact_token_limit`（`qc` 为只读角色豁免只读桶，故不设 `read_only_call_cap`），并在 `EffectiveQCSettings` 中执行**异构模型安全继承规则**（仅当 `qc` 未更换 `model` 或显式声明了 `qc.context_window` 时才继承/应用，防止 `Work=DeepSeek 128K` 的窗口误锁死 `QC=GPT 400K`！）；
  3. 同步对齐 `internal/worker/spec/json_codec.go`、`internal/planner/export.go`、`internal/applyeval/eval.go` 与 `internal/diverge/{export_hcl.go,merge_eval.go}`。
- **严禁触碰的禁区**：
  - **严禁手写禁止 `golden` 元属性逻辑**：所有 HCL 解码继续委托既有 `optionalWholeInt` / `golden` 元属性过滤（遵守 `AGENTS.md` `golden` 红线）；
  - **严禁把 `context_window` 加到 `model_provider` 单例块上**：同一网关 `model_provider` 常被 128K 与 400K 等多个不同模型共享，窗口属性严格归属会话块（`worker` / `qc`）；
  - 本片不修改 `internal/worker/runner/**` 或 `nib/**`（留待 `225` 接线）。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Modify | `internal/worker/spec/schema.go` | `workerAttributes`、`Config`、`Clone()` 与 `WorkerBlock` 解码校验新增 3 个可选属性 |
| Modify | `internal/worker/spec/qc.go` | `qcAllowedAttrs`、`QCConfig` 与 `decodeQCBlock` 新增 `context_window`、`auto_compact_token_limit` 及 `*Set` 标记 |
| Modify | `internal/worker/spec/session_settings.go` | `EffectiveSessionSettings` 与 `EffectiveQCSettings` 实现异构模型安全窗口继承 |
| Modify | `internal/worker/spec/json_codec.go` | JSON 序列化/反序列化透传新增字段（保持 `omitempty` 零破坏） |
| Modify | `internal/planner/export.go` | Plan `cty` 对象导出新增属性供动态节点/Diverge 读取 |
| Modify | `internal/applyeval/eval.go` | `dynamic_worker` / `serialized_worker` Apply 期求值透传新增属性 |
| Modify | `internal/diverge/export_hcl.go`、`internal/diverge/merge_eval.go` | `sofa diverge` HCL 渲染与覆盖求值支持新增属性 |
| Modify | `internal/worker/spec/worker_test.go`、`internal/worker/spec/session_settings_test.go` | 覆盖默认值、负数/零拒绝、`auto_compact_token_limit > context_window` 拒绝与异构 QC 模型窗口隔离单测 |
| Modify | `internal/applyeval/eval_test.go`、`internal/diverge/merge_eval_test.go` | 覆盖动态展开与 Diverge 覆盖往返单测 |

---

## 3. 保姆级实现步骤与精确代码骨架

### 步骤 3.1：`internal/worker/spec/{schema.go,qc.go,session_settings.go,json_codec.go}`

1. 在 `Config`（`schema.go`）新增：
   ```go
   ContextWindow         int64
   AutoCompactTokenLimit int64
   ReadOnlyCallCap       int
   ```
   并在 `workerAttributes` 注册 `"context_window"`、`"auto_compact_token_limit"`、`"read_only_call_cap"`。
2. 解码与校验规则（写一个 `<= 35` 行的辅助函数 `decodeContextAndReadQuotaAttrs` 避免撑长原有解码函数）：
   - 未设置或显式 `null` → 字段置 `0`；
   - 若显式配置，必须是正整数（`<= 0` 或带小数直接返回 HCL 诊断错误：`"<attr> must be a positive integer"`）；
   - 若 `ContextWindow > 0 && AutoCompactTokenLimit > 0 && AutoCompactTokenLimit > ContextWindow`，返回诊断错误：`"auto_compact_token_limit (%d) must not exceed context_window (%d)"`。
3. 在 `QCConfig`（`qc.go`）新增：
   ```go
   ContextWindow            int64
   ContextWindowSet         bool
   AutoCompactTokenLimit    int64
   AutoCompactTokenLimitSet bool
   ```
   同样校验正整数，以及当 `qc` 内两者均显式大于 0 时 `AutoCompactTokenLimit <= ContextWindow`。
4. **异构模型安全继承（`session_settings.go` 的 `EffectiveQCSettings`）**：
   - 判断 `sameModel := qc == nil || strings.TrimSpace(qc.Model) == "" || strings.TrimSpace(qc.Model) == strings.TrimSpace(worker.Model)`；
   - 若 `sameModel` 为真，初始继承 `worker.ContextWindow` 与 `worker.AutoCompactTokenLimit`；若 `sameModel` 为假（即 `qc` 切换到了另一个模型，如 `Work="deepseek-v4.1-flash-1214"`, `QC="gpt-6.3-astra"`），**默认不继承 `worker` 的窗口限制（初始置 `0`）**！
   - 随后若 `qc != nil && qc.ContextWindowSet`，用 `qc.ContextWindow` 覆盖（若新 `ContextWindow > 0` 且此前继承的 `AutoCompactTokenLimit > qc.ContextWindow`，自动清零未显式设置的 `AutoCompactTokenLimit`）；若 `qc != nil && qc.AutoCompactTokenLimitSet`，用 `qc.AutoCompactTokenLimit` 覆盖。

### 步骤 3.2：对齐 `planner`、`applyeval` 与 `diverge`

参考 `checkpoint_every_tool_calls` 在这四个文件中的既有写法（用 `gopls references` 或直接定位 `CheckpointToolCalls` 所在行旁）：
1. `internal/planner/export.go`：在导出的 worker/qc `cty` map 中导出 `"context_window"`、`"auto_compact_token_limit"`、`"read_only_call_cap"`（值为 `0` 时导出 `cty.NumberIntVal(0)` 或与 `checkpoint_every_tool_calls` 一致的约定）；
2. `internal/applyeval/eval.go`：在解析动态 worker 元素配置及 `qc` 子块时读取这 3 个属性并执行同样的正整数及 `auto_compact_token_limit <= context_window` 校验；
3. `internal/diverge/export_hcl.go` 与 `internal/diverge/merge_eval.go`：仅当值 `> 0` 时在生成的 HCL 块中渲染该属性，并在 `merge_eval.go` 支持在 `sofa diverge` 覆盖块中修改这 3 个属性（例如节点因第三方野模型 `contextWindowExceeded` 失败后，操作员可直接通过 `sofa diverge` 补上 `context_window = 128000` 原地分叉修复！）。

---

## 4. 必过单测清单与精确验收命令

1. `TestWorkerSpec_ContextWindowAndReadQuotaValidation`：
   - 未配置与 `null` 时三项均为 `0`；
   - 配置 `context_window = 128000`、`auto_compact_token_limit = 115200`、`read_only_call_cap = 40` 精确解码且 JSON 编解码往返无损；
   - 配置 `0`、`-1` 或 `auto_compact_token_limit = 130000 > context_window = 128000` 在 Plan 校验期精准报错。
2. `TestEffectiveQCSettings_HeterogeneousModelDoesNotInheritWorkerContextWindow`：
   - `worker.Model = "deepseek-v4.1-flash-1214"`, `worker.ContextWindow = 128000`：
     - 当 `qc.Model == ""` 时，`EffectiveQCSettings` 继承 `ContextWindow == 128000`；
     - 当 `qc.Model == "gpt-6.3-astra"` 且未设 `qc.ContextWindow` 时，`EffectiveQCSettings.ContextWindow == 0`（绝不误锁 128K！）；
     - 当 `qc.Model == "gpt-6.3-astra"` 且显式设 `qc.ContextWindow = 400000` 时，`EffectiveQCSettings.ContextWindow == 400000`。
3. `TestApplyEvalAndDiverge_ContextWindowRoundTrip`：验证 `dynamic_worker` 求值及 `sofa diverge` 覆盖 `context_window = 128000` 完整生效。

### 本片验收门禁命令

```bash
go test ./internal/worker/spec/... ./internal/planner/... ./internal/applyeval/... ./internal/diverge/... -count=1
go run ./scripts/check-go-quality.go
```
