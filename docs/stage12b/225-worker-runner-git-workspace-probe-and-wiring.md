# 分片 225：`internal/worker/runner` 零抢锁双目录 `GitWorkspaceProbe` 实现与会话参数全链路接线

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [anti-amnesia-and-read-loop-design.md](./anti-amnesia-and-read-loop-design.md)（第 4.1 节与铁律 6）。
> **前置依赖**：`223`、`224`。
> **工作量预算**：`C=3, B=2, L=1 (≈600 LOC run_attempt_helpers 挂载段), S=2, G=0 => SWU=8`（上限 `<=12`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  在宿主侧 `internal/worker/runner` 实现 `nib/session.WorkspaceProbe` 并完成从 HCL `workerspec.Config` 到 `nib/session` 与 `nib/harness/runtime.SessionConfig` 的全链路接线：
  1. 新建 `internal/worker/runner/workspace_probe.go`：实现 `GitWorkspaceProbe`：
     - 同时采集 **`workWorkspaceDir`**（在 `container_nesting` 模式下为容器实时写入的 `work-workspace`，而非滞后的 `trusted-repo`！）与 **`artifactsDir`**（容器 `/.sofa/artifacts` / Host `.sofa/artifacts`，保障只写 Artifact 的纯分析/纯报告任务 100% 正常触发 `WorktreeMutated` 回血！）；
     - 所有 Git 子进程强制带 `GIT_OPTIONAL_LOCKS=0`、`GIT_TERMINAL_PROMPT=0` 与 `--no-optional-locks status --porcelain=v1 -z -uall`（`-uall` 展开新建未跟踪子目录如 `specs/213a/` 下的每个具体文件，防外层目录 `mtime` 不变漏检！）；
     - 严格过滤排除 `.git/`、运行时内部 `.sofa/{session-store,tool-ipc,skills,tools,imports}` 以及**未落入 `WritablePaths` 或命中 `forbiddenPrefixes` 的越权路径**（防越权写骗回血）；
     - 在 `IncludeHandoffDetails == true`（主动换脑时刻）采集 `git --no-optional-locks diff --stat <base_sha>...HEAD`、最近 3 条 `git --no-optional-locks log -n 3 --stat` 与 `status --short` + 已生成产物清单；
  2. 在 `internal/worker/runner/{run_attempt_helpers.go,sofa_session_bridge.go}` 中将 `GitWorkspaceProbe`、`ReadOnlyCallCap`、`ContextWindowTokens` 与 `AutoCompactTokenLimit` 注入 Work 与 QC 会话配置。
- **严禁触碰的禁区**：
  - 严禁省略 `--no-optional-locks` 或 `GIT_OPTIONAL_LOCKS=0`（否则高频 `PostToolUse` 探测会创建 `.git/index.lock` 打爆容器内正在运行的模型 Git 命令）；
  - 严禁省略 `-uall`（否则未跟踪新目录内的二次文件编辑无法改变 `Digest`）；
  - 严禁在 `container_nesting` 模式下对 `st.roots.workspaceDir`（`trusted-repo`）采样而漏掉 `st.workWorkspaceDir`（`work-workspace`）。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Create | `internal/worker/runner/workspace_probe.go` | `GitWorkspaceProbe` 实现：双目录指纹、`GIT_OPTIONAL_LOCKS=0`、`-uall`、越权过滤、5000 条封顶与换脑 Diff 摘要 |
| Modify | `internal/worker/runner/run_attempt_helpers.go` | 构建 Work / QC 会话配置时挂载 `GitWorkspaceProbe` 及 `ContextWindowTokens`/`AutoCompactTokenLimit`/`ReadOnlyCallCap` |
| Modify | `internal/worker/runner/sofa_session_bridge.go` | 确保新 `SofaWorkerExecutor` (`sofa.worker.v1`) 桥接路径同步挂载 `GitWorkspaceProbe` 与窗口配置 |
| Create | `internal/worker/runner/workspace_probe_test.go` | 真实本地 Git 仓库测试：`-uall` 未跟踪子目录二次编辑、`.gitignore` 缓存不假回血、`artifactsDir` 回血、越权路径不回血、零 `index.lock` |

---

## 3. 保姆级实现步骤与精确代码骨架

### 步骤 3.1：实现 `internal/worker/runner/workspace_probe.go`（拆分为 6 个 `<= 45` 行的小函数）

1. 配置结构体：
   ```go
   const (
   	maxProbeStatEntries   = 5000
   	probeGitCommandTimout = 5 * time.Second
   )

   type GitWorkspaceProbeConfig struct {
   	WorkDir           string   // st.workWorkspaceDir (real-time container worktree)
   	ArtifactsDir      string   // st.roots.artifactsDir (/.sofa/artifacts or .sofa/artifacts)
   	BaseSHA           string   // st.baseSHA for handoff diff --stat
   	WritablePaths     []string // st.req.Worker.WritablePaths
   	ForbiddenPrefixes []string // st.cfg.forbiddenPrefixes
   }
   ```
2. **零抢锁 Git 命令执行器 `runGitReadOnly(ctx, dir string, args ...string) ([]byte, error)`**：
   - 用 `context.WithTimeout(ctx, probeGitCommandTimout)` 兜底；
   - `fullArgs := append([]string{"--no-optional-locks"}, args...)`；
   - `cmd := exec.CommandContext(tctx, "git", fullArgs...)`，`cmd.Dir = dir`；
   - `cmd.Env = withProbeGitEnv(os.Environ())`（确保覆盖设置 `GIT_OPTIONAL_LOCKS=0`、`GIT_TERMINAL_PROMPT=0`，逻辑对齐 `sidecar_executor.go` 的 `withSidecarGitOptionalLocks`）。
3. **工作树指纹采集 `collectWorktreeEntries(ctx, cfg) (headSHA string, entries []string, changedPaths []string, err error)`**：
   - 调 `runGitReadOnly(ctx, cfg.WorkDir, "rev-parse", "HEAD")` 取 `headSHA`；
   - 调 `runGitReadOnly(ctx, cfg.WorkDir, "status", "--porcelain=v1", "-z", "-uall")`：
     - 按 NUL (`\x00`) 解析 `--porcelain=v1 -z` 条目（注意 `R ` / `C ` 重命名条目在 `-z` 模式下紧跟第二个 NUL 分隔的源路径，需正确跳过第二个 token！）；
     - 过滤规则 `isEligibleWorkspacePath(relPath, cfg)`：
       1. 归一化为正斜杠相对路径 `rel := filepath.ToSlash(strings.TrimSpace(rawPath))`；
       2. 排除 `.git`、`.git/**`、以及运行时内部 `.sofa/`（注意：Host 模式下 `ArtifactsDir` 位于 `.sofa/artifacts`，单独由下一步 `collectArtifactEntries` 统一扫描，故工作树扫描统一跳过 `.sofa/` 前缀避免重复）；
       3. 调用 `internal/git` 现成的 `FindUnauthorizedPathsWithForbidden([]git.ChangedPath{{Path: rel}}, cfg.WritablePaths, cfg.ForbiddenPrefixes)`——**若该路径属于未授权越权路径，直接跳过**（绝不纳入 `Digest`，防止模型写越权文件骗满 35 张只读券！）；
     - 对过滤后排序去重的 `relPaths`：前 `maxProbeStatEntries (5000)` 项执行 `os.Lstat(filepath.Join(cfg.WorkDir, filepath.FromSlash(rel)))`：
       - 文件存在：记录 `fmt.Sprintf("W:%s:%s:%d:%d", xyStatus, rel, info.Size(), info.ModTime().UnixNano())`；
       - 文件已删除（`D`）：记录 `fmt.Sprintf("W:%s:%s:deleted", xyStatus, rel)`；
     - 若总条目数 `> maxProbeStatEntries`，追加一条 `fmt.Sprintf("W_OVERFLOW:%d", len(relPaths))`。
4. **产物目录指纹采集 `collectArtifactEntries(artifactsDir string) (entries []string, relNames []string)`**：
   - 若 `artifactsDir == ""` 或目录不存在返回空；
   - `filepath.WalkDir(artifactsDir, ...)`（最多采集 `maxProbeStatEntries` 个普通文件）：对每个文件记录 `fmt.Sprintf("A:%s:%d:%d", rel, info.Size(), info.ModTime().UnixNano())` 及 `"artifact:" + rel`。
5. **组合 SHA-256 与按需换脑详情**：
   - 将 `headSHA` + 排序后的 `workEntries` + `artifactEntries` 写入 `sha256.New()` 得到十六进制 `Digest`；
   - 仅当 `req.IncludeHandoffDetails == true` 时（平时高频 `PostToolUse` 绝不跑 `diff` 和 `log`！），额外调用：
     - `diff --stat <baseSHA>...HEAD`（`baseSHA` 为空则 `diff --stat HEAD`）；
     - `log -n 3 --stat --oneline`；
     - `status --short -uall`（截断至 `4 KiB` 并附上 `artifactsDir` 中已存在的文件列表）。

### 步骤 3.2：在 `run_attempt_helpers.go` 与 `sofa_session_bridge.go` 挂载

1. **Work 会话**：
   - 构造 `probe := NewGitWorkspaceProbe(GitWorkspaceProbeConfig{WorkDir: st.workWorkspaceDir, ArtifactsDir: st.roots.artifactsDir, BaseSHA: st.baseSHA, WritablePaths: st.req.Worker.WritablePaths, ForbiddenPrefixes: st.cfg.forbiddenPrefixes})`；
   - 传入 `WorkSessionConfig.WorkspaceProbe = probe`、`WorkSessionConfig.ReadOnlyCallCap = st.req.Worker.ReadOnlyCallCap`；
   - 传入 `BaseSession.ContextWindowTokens = st.req.Worker.ContextWindow`、`BaseSession.AutoCompactTokenLimit = st.req.Worker.AutoCompactTokenLimit`。
2. **QC 与 Expert 会话**：
   - 通过 `workerspec.EffectiveQCSettings(st.req.Worker)`（或 `qc` 配置）解析出 QC 的 `ContextWindow` 与 `AutoCompactTokenLimit` 写入 `QCBaseSession`；
   - 可选传入只读 `WorkspaceProbe`（QC 的 `SessionRole = "qc"` 自动豁免令牌桶扣减，仅启用同快照 3 次完全等价查询防呆）。

---

## 4. 必过单测清单与精确验收命令

在 `internal/worker/runner/workspace_probe_test.go` 中使用**真实本地临时 Git 仓库**（严禁 mock `git` stdout！）编写以下 5 个测试：
1. `TestGitWorkspaceProbe_UntrackedSubdirSecondEditChangesDigest`：
   - 在真实 Git 仓新建未跟踪目录 `specs/213a/spec.md`（内容 `"v1"`）采集 `d1`；
   - 紧接着编辑已存在的 `specs/213a/spec.md`（改为 `"v1-extended-content"`，确保大小或纳秒时间戳变化）采集 `d2`；
   - 断言 `d1 != d2`（证明 `-uall` 生效，未跟踪子目录内持续写文档 100% 识别推进！）。
2. `TestGitWorkspaceProbe_GitignoredCacheAndUnauthorizedPathDoNotChangeDigest`：
   - `.gitignore` 写入 `.pytest_cache/`，`WritablePaths = ["internal/**"]`；
   - 往 `.pytest_cache/cache.db` 写文件，并往未授权的 `README.md` 写文件；
   - 断言两次采集的 `Digest` **完全不变**（既防测试缓存假回血，又防越权写骗回血！）。
3. `TestGitWorkspaceProbe_ArtifactsDirWriteChangesDigestWithCleanWorktree`：
   - `/workspace` 保持 100% 干净零改动，往独立的 `artifactsDir/summary.md` 写入交付报告；
   - 断言 `Digest` 发生变化且 `ChangedFiles` 包含 `"artifact:summary.md"`。
4. `TestGitWorkspaceProbe_NeverCreatesIndexLock`：
   - 制造 index stat 脏状态后连续调用 `Snapshot` 20 次，同时检查 `.git/index.lock` 从未残留，且当人为预先放置一个只读 `.git/index.lock` 模拟并发 Git 操作时，`Snapshot` 依然 **0 报错成功返回**（直接证明 `--no-optional-locks` + `GIT_OPTIONAL_LOCKS=0` 真正生效！）。
5. `TestGitWorkspaceProbe_HandoffDetailsIncludesDiffStatAndRecentCommits`：提交 2 个 commit 后以 `IncludeHandoffDetails: true` 采样，验证 `DiffStat`、`RecentCommits` 与 `StatusShort` 非空且准确。

### 本片验收门禁命令

```bash
go test ./internal/worker/runner/... -run "TestGitWorkspaceProbe|TestWorker" -count=1
go test ./internal/worker/runner/... -count=1
go run ./scripts/check-go-quality.go
```
