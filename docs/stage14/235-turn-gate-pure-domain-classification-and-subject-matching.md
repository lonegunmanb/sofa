# 分片 235：新建 `nib/session/gen/turngate/domain` 无锁纯函数域（三级主语配对、从严分类与分级 `ReadOnlyExecMode`）

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [stateless-plugin-and-verified-turn-gate-design.md](./stateless-plugin-and-verified-turn-gate-design.md)。
> **所属阶段**：阶段 B（`TurnGate` 纯函数域、单规格双切点 TLC 穷举证明与 `nib` 平滑双协议接线）
> **前置依赖**：`232`、`234`。
> **工作量预算**：`C=3, B=1, L=1 (≈1.0k LOC), S=5, G=0 => SWU=10`（上限 `<=12`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  新建受 `cmd/hookspurity`（`HP001`–`HP005`）保护的纯函数包 `nib/session/gen/turngate/domain`（**100% 零 `"sofa_*"` 工具名硬编码**），覆盖 4 个真实插件的全部载荷差异与安全边界：
  1. **从严分类与分级 `ReadOnlyExecMode` 白名单（`manifest.go`）**：实现 `WRITE > EXEC > UNSPECIFIED > READ > META` 偏序合并；在 `read_only` 会话下硬拒绝一切 `WRITE` 工具与未注册 `UNSPECIFIED`/非白名单 MCP 工具，并按 `ReadOnlyExecMode`（`ReadOnlyExecAllow` / `ReadOnlyExecPureReadOnly` / `ReadOnlyExecDeny`）精准管控 `EXEC`；实现 `subagent_id != ""` 子代理 `READ`/`META` 免扣父会话只读桶但子代理 `WRITE`/`EXEC` 照常受只读与暂停门禁约束；
  2. **三级无偷占跨通道配对（`correlate.go`）**：
     - **Tier-1 短路优先**：`tool_call_id != ""` 精确命中在途槽位 `bound_ids` 时**立即返回，不解析任何参数**（兼容全空 `TOOL_EXECUTION_COMPLETE.arguments_json` 与 Claude 大参数截断）；
     - **Tier-2 主语归一配对**：按 `(EffectiveCategory, CanonicalToolFamily, PrimarySubjectKey)` 匹配——`EXEC` 同时解析 `string` 与 `[]string` `command`/`cmd` 并统一剥离 `sh/bash/powershell/pwsh -c/-lc/-Command`；`READ`/`WRITE` 解析 `path_arg_keys`、`apply_patch` 文件头与 `changes[].path` 并相对 `workDir` 归一；宿主返回 `ModifiedArgumentsJson`（`A -> A'`）时同步双绑 `SubjectKey(A)` 与 `SubjectKey(A')`；`STREAM_START` 主语为空时仅在同族唯一未绑定单槽（`count == 1`）回退绑定；
     - **Tier-3 绝不偷占**：主语非空且失配时保守独立建槽或忽略孤立完成帧，**严禁跨参偷占兄弟在途槽位**；
  3. **四条件孤儿判定与配额/通知纯计算（`policy.go`）**：严格限定仅 `Approved && ExpectsStreamStart && !StreamStarted && ApprovedStep < ModelStepSeq` 可在 `FlushAck` 后回收为 `ABANDONED_PRE_EXEC`；双通道升级拒止时回滚预扣只读券；通用 `HostToolBarrierPolicy` 判定；修复 `HANDOFF_DRAINING` post-checkpoint 引导文案与 `!SupportsPostToolContext` 告警保全。
- **严禁触碰的禁区**：
  - `domain` 包内严禁出现任何 `"sofa_*"` 字符串常量、`sync`、`go`、`time.Now` 或外部 I/O（铁律 4）；
  - 严禁在本片改动现有 `nib/session/gates.go`（留待 `238`）。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Create | `nib/session/gen/turngate/domain/types.go` | 纯值语义 `TurnGateDomain`、`ReadOnlyExecMode`、`HostToolBarrierPolicy` 与槽位指纹结构 |
| Create | `nib/session/gen/turngate/domain/manifest.go` | 从严类别合并、分级 `read_only` 白名单拒绝与 `subagent_id` 策略纯函数 |
| Create | `nib/session/gen/turngate/domain/subject.go` | `string`/`[]string` Shell 剥壳、补丁/路径相对 `workDir` 归一与 `web_search`/MCP 主语提取 |
| Create | `nib/session/gen/turngate/domain/correlate.go` | Tier-1 `call_id` 短路、Tier-2 `(Cat, Family, Subject)` + `ModifiedArgumentsJson` 双绑与零偷占算法 |
| Create | `nib/session/gen/turngate/domain/policy.go` | 四条件孤儿回收、双通道拒止配额回滚、`META` 草稿有界豁免与 `pendingAdvisoryContext` 单次消费 |
| Create | `nib/session/gen/turngate/domain/correlate_test.go` | 覆盖 Codex `[]string bash -lc` vs `hook` 字符串、空 `Changes` 单槽回退、Copilot `A->A'` 改写与双 `bash` 零偷占 |
| Create | `nib/session/gen/turngate/domain/policy_test.go` | 覆盖 `ExpectsStreamStart=false`（`write_stdin`/Claude/AGY）绝不误回收、`ReadOnlyExecMode` 三档与双通道回滚 |

---

## 3. 核心契约与验收标准

1. **真实跨插件载荷 100% 精确合并且零偷占**：`correlate_test.go` 用真实 Codex（`Bash`+字符串命令 vs `shell`+`["/bin/bash","-lc",...]`+`cwd`）、Copilot（无 ID `HOOK` + `ModifiedArgumentsJson` vs `call_xxx` `STREAM`）、Claude（超大截断 `TOOL_EXECUTION_START` + 同 `tool_use_id`）夹具逐一验证合并成功且并发异参调用 0 偷占。
2. **纯度与复杂度门禁**：`go run ./cmd/hookspurity ./nib/session/gen/turngate/domain/...` 零告警；所有函数 `funlen <= 80`、`gocognit <= 30`；`go test -race ./nib/session/gen/turngate/domain/...` 与 `go run ./scripts/check-go-quality.go` 全绿。
