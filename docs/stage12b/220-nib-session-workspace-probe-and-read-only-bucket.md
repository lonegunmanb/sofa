# 分片 220：`nib/session` 零 Git 工作树探测接口、封顶只读令牌桶与同快照重复读锁

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [anti-amnesia-and-read-loop-design.md](./anti-amnesia-and-read-loop-design.md)（尤其第 4.1–4.2 节）。
> **前置依赖**：`219`。
> **工作量预算**：`C=3, B=1, L=0 (纯新增独立文件), S=3, G=0 => SWU=7`（上限 `<=12`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  在 `nib/session` 中以**纯内存、零外部依赖、零 Git 字面量**的方式新建防只读空转的三个核心基础组件（暂不改 `gates.go` 与 `runner.go`，留待 `221` 接线）：
  1. `nib/session/workspace_probe.go`：定义与开发流派完全解耦的 `WorkspaceSnapshot`、`WorkspaceProbe` 接口，以及复合 Shell 命令分类器 `ClassifyShellCommand`（剥离前导 `cd` 与 `KEY=VAL`，识别纯查看命令 vs 验证测试命令 vs 通用执行命令）；
  2. `nib/session/read_budget.go`：实现封顶只读令牌桶 `CappedReadOnlyBucket`（`Cap=35`、`VerifierRefill=15` 每快照限 1 次、`ProbationLimit=2` 每快照试探门、软水位 `<=10` 提醒、`CallsSinceLastMutation` 计数、只读角色与协议工具豁免）与同工作树快照重复读锁 `SnapshotReadDedup`（`count==2` 提示、`count>=3` 硬拒、`Digest` 变化自动清空）。
- **严禁触碰的禁区**：
  - **绝对红线（铁律 2）**：`nib/session` 生产文件**严禁 `import "os/exec"`，且严禁在任何字符串字面量中出现单独的 `"git"`**（注意：`nib/session/git_free_guard_test.go` 第 48 行会扫描 AST 中所有 `value == "git"` 的字符串字面量！在 `ClassifyShellCommand` 匹配版本控制只读子命令时，请使用前缀匹配如 `strings.HasPrefix(cmdLine, "git ")` 或匹配 `"git "` 带空格前缀，**绝对不要写 `"git"` 精确字面量**，写完必跑 `go test ./nib/session -run TestProductionFilesNeverInvokeGit` 验证！）；
  - **绝对红线（业务红线 2）**：严禁出现 `.md`、`.go`、`specs/` 等后缀或目录名硬编码；
  - 本片不修改 `gates.go`、`checkpoint_watchdog.go` 或 `runner.go`。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Create | `nib/session/workspace_probe.go` | `WorkspaceSnapshot`、`WorkspaceProbe` 接口与 `ClassifyShellCommand` 复合命令分类器 |
| Create | `nib/session/read_budget.go` | `CappedReadOnlyBucket` 封顶令牌桶与 `SnapshotReadDedup` 快照幂等读锁 |
| Create | `nib/session/read_budget_test.go` | 覆盖轮转只读熔断、复合命令剥离、测试限 1 次回血、空写不回血、Probation 锁死与重复读锁的完整单测 |

---

## 3. 保姆级实现步骤与精确代码骨架

### 步骤 3.1：编写 `nib/session/workspace_probe.go`（避开 `"git"` 精确字面量陷阱！）

1. 定义抽象快照与探测接口：
   ```go
   // WorkspaceSnapshot captures an opaque, workflow-agnostic physical fingerprint of the
   // writable workspace and artifact output directories.
   type WorkspaceSnapshot struct {
   	Digest        string   // Empty means probe unavailable; non-empty changes iff eligible files changed
   	ChangedFiles  []string // Sorted relative paths modified/untracked at this snapshot (including artifacts)
   	DiffStat      string   // Populated only when IncludeHandoffDetails is true
   	RecentCommits string   // Populated only when IncludeHandoffDetails is true
   	StatusShort   string   // Populated only when IncludeHandoffDetails is true
   }

   // WorkspaceProbeRequest controls whether expensive diff/log summaries are collected.
   type WorkspaceProbeRequest struct {
   	IncludeHandoffDetails bool
   }

   // WorkspaceProbe is implemented by the host runner outside nib/session so nib/session
   // remains 100% free of os/exec and version-control CLI invocations.
   type WorkspaceProbe interface {
   	Snapshot(ctx context.Context, req WorkspaceProbeRequest) (WorkspaceSnapshot, error)
   }
   ```
2. 实现 `ShellCommandClass` 与 `ClassifyShellCommand(raw string) ShellCommandClass`（每个辅助函数 `<= 40` 行）：
   - 枚举值：`ShellCommandUnknown`、`ShellCommandPureRead`、`ShellCommandVerifier`；
   - 按 `&&`、`||`、`;`、`|`、`\n` 切分子段（忽略引号内的分隔符，写一个 30 行的轻量单双引号状态循环 `splitShellSegments`）；
   - 对每个非空子段调用 `stripLeadingEnvAndCd(seg)`：剥离前导 `FOO=bar` 赋值词；若首词是 `cd` / `pushd`，该子段视作目录切换辅助段跳过（若整条命令只有 `cd`，归为 `ShellCommandPureRead`）；若包含重定向写操作符（`>`、`>>`、`tee `、`sed -i`、`perl -pi`、`gofmt -w`、`gopls rename -w`），立即判定整条命令为 `ShellCommandUnknown`（绝不当作纯读拦杀！）；
   - **纯查看子段判定 `isPureReadSegment(seg)`**：
     - 首词在 `cat`, `head`, `tail`, `less`, `more`, `nl`, `wc`, `ls`, `dir`, `tree`, `pwd`, `which`, `whereis`, `stat`, `file`, `rg`, `grep`, `egrep`, `fgrep`, `find`, `fd`, `jq` 中；或 `sed` 且不含 `-i`/`--in-place`；或 `awk` 且不含 `system(`/`>`；或 `go doc ` / `go list ` / `gopls references` / `gopls definition` / `gopls symbols` / `gopls workspace_symbol`；
     - 版本控制只读查询：检查 `strings.HasPrefix(seg, "git ")`（**再次提醒：用 `"git "` 带尾空格，严禁写 `"git"` 裸字面量以遵守 `TestProductionFilesNeverInvokeGit`！**），去掉前缀与 `--no-optional-locks` / `-C <dir>` 后若子命令为 `status`, `diff`, `log`, `show`, `blame`, `grep`, `rev-parse`, `ls-files`, `branch`（无 `-D`/`-d`/`-m`），归为纯读；
     - 仅当**所有有效子段均为纯读**时，整条命令返回 `ShellCommandPureRead`。
   - **验证测试子段判定 `isVerifierSegment(seg)`**：
     - 包含 `go test`, `go vet`, `go build`, `golangci-lint`, `hookspurity`, `nibboundary`, `check-go-quality`, `pytest`, `uv run pytest`, `python -m pytest`, `python3 -m pytest`, `cargo test`, `cargo check`, `npm test`, `pnpm test`, `vitest`, `tsc --noEmit` 之一时，整条命令返回 `ShellCommandVerifier`。

### 步骤 3.2：编写 `nib/session/read_budget.go`

1. **常量与配置**：
   ```go
   const (
   	DefaultReadOnlyCallCap          = 35
   	DefaultVerifierRefillTokens     = 15
   	DefaultReadOnlySoftWarnTokens   = 10
   	DefaultProbationPassesPerDigest = 2
   )
   ```
2. **`CappedReadOnlyBucket` 核心方法拆分（保持每函数 `<= 50` 行）**：
   - `IsExemptSession(role, permissionMode string) bool`：当 `isReadOnlyCheckpointRole(role)`、`strings.EqualFold(strings.TrimSpace(role), "qc-negotiation")` 或 `strings.EqualFold(strings.TrimSpace(permissionMode), "read_only")` 时返回 `true`（令牌桶所有 `CheckPreTool` 恒放行，`RecordPostTool` 恒无操作）。
   - `IsExemptProtocolTool(toolName string) bool`：覆盖 `sofa_checkpoint`, `sofa_complete_work`, `sofa_request_decision`, `sofa_post_message`, `sofa_pause`, `sofa_pause_for_human`, `sofa_escalate`, `sofa_qc_submit_verdict`, `sofa_qc_report_issue`, `sofa_qc_respond_review`, `sofa_qc_resolve_disputes`, `sofa_arbitrator_submit_opinion`。
   - `Admit(cat runtime.ToolCategory, toolName, commandPreview string) (allow bool, denyReason string, consumedProbation bool)`：
     - 豁免会话或协议工具 → `(true, "", false)`；
     - `Tokens > 0` → `(true, "", false)`（`Tokens > 0` 时不做脆弱正则拦截，全靠事后物理指纹结算）；
     - `Tokens == 0` 锁门态：
       1. `cat == runtime.ToolCategoryWrite`（或已知结构化写工具族 `apply_patch`/`write_file`/`edit_file`）→ `(true, "", false)`；
       2. `cat == runtime.ToolCategoryRead`（或 `isReadOnlyBuiltInTool(toolName)`）→ `(false, formatQuotaExhaustedDeny(b.cap), false)`；
       3. `cat == runtime.ToolCategoryExec` 且 `ClassifyShellCommand(commandPreview) == ShellCommandPureRead` → `(false, formatQuotaExhaustedDeny(b.cap), false)`（**快拒且不扣 `probationUsed`**！）；
       4. 其余 `EXEC` / `Unspecified`：若 `b.probationUsed < DefaultProbationPassesPerDigest`，`b.probationUsed++` 并返回 `(true, "", true)`；否则返回 `(false, formatProbationLockedDeny(b.cap), false)`。
   - `Settle(succeeded bool, newDigest, commandPreview string, isProtocol bool) (advisory string, mutated bool)`：
     - 豁免会话或 `isProtocol` → `("", false)`；
     - 若 `!succeeded` 且无物理变更（`newDigest == "" || newDigest == b.currentDigest`）：工具执行报错本身（如命令语法错误）仍消耗探索步（`Tokens = max(0, Tokens-1)`, `CallsSinceLastMutation++`），防止靠故意构造报错的读命令无限偷看 `stderr`；
     - 若 `b.currentDigest == "" && newDigest != ""`：首次建立基线 `b.currentDigest = newDigest`（首步初始化不误判为 `WorktreeMutated`！建议在会话启动时先调用 `SeedInitialDigest(digest)` 建立初始基线！）；
     - **分支 1（`WorktreeMutated`：`b.currentDigest != "" && newDigest != "" && newDigest != b.currentDigest`）**：更新 `b.currentDigest = newDigest`、`b.tokens = b.cap`、`b.callsSinceLastMutation = 0`、`b.probationUsed = 0`、`b.verifierUsedAtDigest = ""`，返回 `("", true)`；
     - **分支 2（`FreshVerifierRun`：`succeeded && ClassifyShellCommand(commandPreview) == ShellCommandVerifier && b.currentDigest != "" && b.verifierUsedAtDigest != b.currentDigest`）**：置 `b.verifierUsedAtDigest = b.currentDigest`，`b.tokens = min(b.cap, b.tokens + DefaultVerifierRefillTokens)`，`b.probationUsed = 0`（注意 `b.callsSinceLastMutation` **不归零**而是保持原值），返回 `("", false)`；
     - **分支 3（普通无推进调用）**：`if b.tokens > 0 { b.tokens-- }`，`b.callsSinceLastMutation++`；若 `b.tokens > 0 && b.tokens <= DefaultReadOnlySoftWarnTokens`，返回客观倒计时单行文本：`fmt.Sprintf("[HARNESS BUDGET] Read-only exploration quota remaining: %d/%d calls without workspace file changes. Converge on a hypothesis and edit files or run a verification test soon.", b.tokens, b.cap)`。
3. **`SnapshotReadDedup` 幂等重复读锁**：
   - `BuildCanonicalReadKey(cat runtime.ToolCategory, toolName string, argsJSON []byte, commandPreview string) (string, bool)`：
     - 对 `ToolCategoryRead`（或已知只读工具）：规范化 JSON 参数键值（去掉空白差异）得到 `"read:" + strings.ToLower(toolName) + ":" + canonicalArgs`；
     - 对 `ToolCategoryExec` 且 `ClassifyShellCommand(commandPreview) == ShellCommandPureRead`：合并连续空白得到 `"exec:" + normalizedCmd`；
     - 其他工具返回 `("", false)`（非纯读调用不参与重复读锁）。
   - `OnDigestChanged(newDigest string)`：若 `newDigest != d.digest`，清空 `d.counts` 并更新 `d.digest = newDigest`。
   - `CheckBefore(key string) (allow bool, denyReason string)`：若 `key != ""` 且 `d.counts[key] >= 2`（即当前已是第 3 次完全相同查询），直接返回 `(false, "BLOCKED: Duplicate read of unchanged workspace state (already read twice at current worktree snapshot). Use the information already in context or narrow your query to a different symbol/range.")`。
   - `RecordAfter(key string) (notice string)`：`d.counts[key]++`；当 `d.counts[key] == 2` 时返回 `"[HARNESS NOTICE] Workspace has not changed since you last ran this exact read query."`。

---

## 4. 必过单测清单与精确验收命令

在 `nib/session/read_budget_test.go` 中完整编写以下 7 组单元测试：
1. `TestCappedReadOnlyBucket_RotatingReadsWarnAndBlockAt35`：复现 `s213a` 互不重复的 `sed 1,100p → rg foo → sed 101,200p → git status` 序列，断言第 25 次起返回 `[HARNESS BUDGET]`（剩余 `10/35`..`1/35`），第 36 次在 `Admit` 被 `BLOCKED` 拒止。
2. `TestCappedReadOnlyBucket_CompoundPureReadDoesNotBurnProbationPass`：`Tokens == 0` 时连续发 3 次 `cd internal/actor && ENV=1 sed -n '1,80p' actor.go`，断言全部被快拒且 `ProbationUsed == 0`；随后发 `cd internal/actor && go test ./...` 获 `ProbationPass` 放行并触发 `+15` 回血！
3. `TestCappedReadOnlyBucket_VerifierRefillsOncePerSnapshotAndNoOpWriteDoesNotRefill`：同 `Digest` 下第 2 次跑 `go test ./...` 不再回血；`ToolCategoryWrite` 放行后若 `Digest` 未变，`Tokens` 仍为 `0`；一旦 `Digest` 改变（无论改什么后缀），`Tokens` 精确回满 `35`（绝不超过 `35`）且 `CallsSinceLastMutation` 归零。
4. `TestCappedReadOnlyBucket_PythonReadBypassLockedAfterTwoProbationPasses`：`Tokens == 0` 时用 `python3 -c "print(open('a.go').read())"` 消耗完 2 张 `ProbationPass` 且 `Digest` 未变后，第 3 次起彻底锁死全部 `EXEC` 通道，仅允许 `WRITE` 或协议工具。
5. `TestCappedReadOnlyBucket_ReadOnlyRolesAndProtocolToolsExempt`：验证 `qc`、`expert1`、`expert2`、`qc-negotiation` 及 `permission_mode="read_only"` 跑 200 次只读调用 0 拒止；可写会话 `Tokens == 0` 时调 `sofa_checkpoint` / `sofa_request_decision` 100% 放行。
6. `TestSnapshotReadDedup_WarnsOnSecondBlocksOnThirdResetsOnMutation`：包括只读 `qc` 角色在内，同快照同查询第 2 次出 `[HARNESS NOTICE]`、第 3 次 `BLOCKED`，`Digest` 变化后立即解锁可重读。
7. 必须运行现存的 `TestProductionFilesNeverInvokeGit` 确认 0 AST 违规！

### 本片验收门禁命令

```bash
go test ./nib/session/... -count=1
go run ./cmd/hookspurity ./nib/...
go run ./scripts/check-go-quality.go
```
