# Slice 040 — 实现总结（Host WorkerRunner + QC `depth=1` 隔离 + 无容器 `sofa server --dev` E2E）

**状态：QC 修订第 2 轮已处理（verdict `revise` → QC-010 / QC-011 / QC-012 修复并给出 RED→GREEN
证据；QC-009 记账已按本轮实际验证结果重写）。** 初版交付与第 1 轮修订（QC-001 … QC-009）见 §1；
本轮改动见 §2。`spec.md`（Final）、`tasks.md`（含 S10 / S11）、`research.md`（R10 新增
QC-010…QC-012 行）、`data-model.md` §5、`contracts/host-qc-isolation.md`、`plan.md`（Complexity
Tracking）与 `docs/hcl-contract.md` 均已同步。

**本文件只陈述本轮实际执行过的检查。** Podman / MinIO / Dapr 依赖项属**环境受限**，本轮**未**
执行通过，不计入「已验证」（§4）。**已修复但未在本环境端到端验证的保证**单列于 §5。

**治理说明**：本 slice 全程**未执行** `git add` / `git commit` / `git push` / `git checkout` /
`git reset` / `git clean` 或任何分支操作；Git 检查点、压缩与推送由 sofa host 负责。
`.git/` 与 `.sofa/` 控制文件未被改写（唯一写入 `/.sofa/artifacts/summary.md`，为声明产物）。

---

## 1. 修订第 1 轮（QC-001 … QC-009）：摘要

| Issue | 修复要点 | 代表性测试 |
| --- | --- | --- |
| QC-001 | `revertForbiddenPathsIfPresent` 在**每一次** `SaveCheckpoint` 之前执行；`rollbackUnauthorizedIfPresent` 不再因 `writablePaths == nil` 短路 | `TestWorkerRunnerHostAutomaticCheckpointsNeverCommitSofaIntegration` |
| QC-002 | `prepareHostQCWorkspace` 增加 `hostQCStateDirs`，容器 Work 的 `<execRoot>/{artifacts,imports}` 也可正确搬入克隆；缺失源报错 | `TestWorkerRunnerMixedRuntimeQCSeesWorkState` |
| QC-003 | 克隆基线在 gatekeeper 之前采集并复用，不再重新快照 | `TestWorkerRunnerHostQCGatekeeperMutationIsTamper`、`TestWorkerRunnerHostQCGatekeeperMutationWithCleanTreeIntegration` |
| QC-004 | 快照记录目录存在性与权限；`.git` 排除仅限克隆根 | `TestSnapshotHostWorkspace{RecordsDirectories,CoversNestedGitDirectories}` |
| QC-005 | 符号链接按目标字符串记录，不解引用、不拒绝 | `TestSnapshotHostWorkspaceHandlesSymlinks` |
| QC-006 | 绝对 skill 目录越界返回冻结错误，相对路径保持宽松缺失 | `TestPrepareSessionSkillsHostModeRejectsOutsideAbsolutePaths` |
| QC-007 | `fileURLForPath` 逐段 `url.PathEscape` | `TestFileURLForPathEscapesURLSensitiveCharacters`、`TestCLIAdapterCloneShallowSnapshotEscapesURLSensitivePathsIntegration` |
| QC-008 | CLI 宿主 E2E 增加真实 `qc` 块（`qc-model` + `shallow_clone` gatekeeper + marker） | `TestSofaServerDevHostRuntimeEndToEndIntegration`（本轮 **SKIP**，见 §4） |
| QC-009 | 记账按实际验证结果重写 | 本文件、`spec.md` §7、`tasks.md` |

## 2. 修订第 2 轮（QC-010 / QC-011 / QC-012 / QC-009）

每一项先复现（RED，逐字保留失败输出），再修复，再回归（GREEN）。

| Issue | 缺陷（RED 复现结果） | 修复 | GREEN 证据 |
| --- | --- | --- | --- |
| **QC-011**（P2）gatekeeper 早退绕过篡改校验 | 校验调用位于 `gkErr` / `gkFail` 处理**之后**：`error` 分支直接返回 runtime error；`rework` / `failure` 分支多跑一轮 Work；gatekeeper 耗尽的 `fallback` 分支**发布 artifact 并以 `err == nil` 返回** | `hostQC.verifyIsolation()` 移到 `RunGatekeepers` 返回后**立刻**执行（Step 2c2），先于任何出路处理；新增 Step 2c3：无 gatekeeper 的宿主 QC 轮在 LLM 之前也校验 | `TestWorkerRunnerHostQCGatekeeperTamperPrecedesGatekeeperOutcome`（4 个子用例：error / rework / exhausted fallback / plain failure），断言冻结篡改错误、`StatusFailed`、`FallbackArtifacts` 与 `FallbackName` 为空、QC 未启动、Work 只跑 1 轮 |
| **QC-012**（P2）符号链接祖先目录逃出允许根 | 允许根之下的目录只要**祖先**是符号链接指向外部，就通过了纯词法比较，manifest 被读取且路径进入 `SkillDirectories` | 新增 `hostSkillRoots`（bundle / workspace / imports / sandbox mount 源）与 `verifyHostSkillContainment`（对条目与每个根做 `filepath.EvalSymlinks` 后再判定；仅当路径不可解析时保持宽松） | `TestPrepareSessionSkillsHostModeResolvesSymlinkedAncestors`（越界祖先拒绝 / 解析进另一允许根的祖先接受并读到 manifest / `/workspace` → imports 映射仍可加载 / 缺失路径仍宽松）。RED：关掉该检查后越界用例 `An error is expected but got nil` |
| **QC-010**（P1）克隆中的被跟踪符号链接可改写并发布主工作区 | 真实 Git 复现：`escape-link -> ../workspace/allowed/feature.txt`，QC 通过该链接写入克隆 cwd 之外；链接**目标字符串未变**，克隆快照通过，run 报 `err=<nil> status=succeeded`，work 分支被推送，发布的 `allowed/feature.txt` 内容为 `qc-tampered` | 宿主模式没有 jail，且删除越界链接会弄脏工作区（破坏 `require_clean_worktree` gatekeeper）并让 QC 审到不同的树，而 QC-005 要求未变更的被跟踪链接必须合法 → 改为**双重基线**：克隆之前 `captureHostQCSourceBaseline` 记录 `<workspace>`、artifact、import 目录（去重、固定顺序）；`verifyIsolation()` = `verifyUnchanged()`（克隆）+ `verifySourceUnchanged()`（发布态），在 gatekeeper 之后、每轮 LLM QC 之后、无 gatekeeper 轮次各执行一次，失败发生在写 checkpoint 与发布之前 | `TestWorkerRunnerHostQCSymlinkEscapeIsTamperIntegration`（真实裸仓库 + 真实浅克隆 + 真实 host 引擎；QC 确实执行：marker 断言 `host=true`）：`worker runner: qc mutated the work workspace during read-only QC round 1: workspace: allowed/feature.txt`、`StatusFailed`、`CommitSHA` 为空、**work 分支未推送**、`main` 保持不变 |
| **QC-009**（P3）记账与实际不符 | 见 §3 / §4 / §5 | 本文件、`spec.md`（US9/US10、不变量 10–12、失败用例、AC17–AC19、§7）、`tasks.md`（S11、T10.8 更正）、`research.md`（R10 三行）、`data-model.md` §5、`contracts/host-qc-isolation.md`、`plan.md`、`docs/hcl-contract.md` | 文档一致性 |

### 冻结错误串（本轮新增）

| 触发 | 错误 |
| --- | --- |
| QC 改写了将被发布的 Work 状态（工作区 / artifacts / imports） | `worker runner: qc mutated the work workspace during read-only QC round %d: %s: %s`（`%s` = `workspace`｜`artifacts`｜`imports`，再是相对路径） |
| 克隆被改写 | `worker runner: qc workspace tampered during read-only QC round %d: %s`（未变） |
| 宿主 skill 目录越界（含符号链接祖先逃逸） | `worker runner: skill_directories entry %q is outside the permitted host roots (bundle, workspace, imports, or a sandbox mount source)`（未变） |

### 为什么不选「隔离」而是「校验」

宿主 QC 克隆与主工作区是 `<execRoot>` 下的兄弟目录，`git clone` 原样检出被跟踪链接，
`../workspace/...` 这类相对链接必然能解析回发布态；纯 Go 进程没有 `chroot`。三种替代方案都被
否决：jail 需要 root 且不可移植；删除越界链接会弄脏工作区并让 QC 审到不同的树；拒绝未变更的
被跟踪链接违反 QC-005 与冻结蓝图。因此改用「克隆基线 + 发布态基线」两次字节级校验，失败点
固定在任何 checkpoint / 发布动作之前。

## 3. 本轮变更文件

| 文件 | 变更 |
| --- | --- |
| `internal/worker/runner/host_qc.go` | 新增 `hostQCSourceRoot` / `hostQCSourceBaseline`、`captureHostQCSourceBaseline`、`verifySourceUnchanged`、`verifyIsolation`、`firstHostSnapshotOffender`；`hostQCWorkspace.SourceBaseline`；`verifyHostWorkspaceUnchanged` 改为复用共享的 offender 计算 |
| `internal/worker/runner/worker_runner.go` | Step 2c2 校验提前到 `RunGatekeepers` 返回后；新增 Step 2c3（无 gatekeeper 轮次）；`runQCRound` 改用 `verifyIsolation()` |
| `internal/worker/runner/skills.go` | 新增 `hostSkillRoots` + `verifyHostSkillContainment`，在 `os.Lstat` 之前调用 |
| `internal/worker/runner/host_qc_test.go` | 新增 `TestWorkerRunnerHostQCGatekeeperTamperPrecedesGatekeeperOutcome` |
| `internal/worker/runner/runner_test.go` | `mockSandboxEngine` 增加 `errs`（在 `failures` 之前返回） |
| `internal/worker/runner/skills_host_test.go` | 新增 `TestPrepareSessionSkillsHostModeResolvesSymlinkedAncestors` |
| `internal/worker/runner/runner_integration_test.go` | 新增 `TestWorkerRunnerHostQCSymlinkEscapeIsTamperIntegration` |
| `internal/worker/runner/testdata/scriptedplugin/main.go` | `runQC` 增加 `SOFA_SCRIPTED_QC_ESCAPE_WRITE`（写入失败记为 issue `escape_write_rejected`） |
| `specs/040-.../{spec,plan,tasks,research,data-model,summary}.md`、`contracts/host-qc-isolation.md` | 与实现同步（见 §2 QC-009 行） |
| `docs/hcl-contract.md` | QC 快照行改写为「gatekeeper 返回后立刻校验」；新增「QC 不可回写（宿主）」行；skill 目录行补充解析后包含判定 |

## 4. 本轮已执行并通过的检查

| 命令 | 结果 |
| --- | --- |
| `gofmt -l .` | 无输出（clean） |
| `go build ./...` | OK |
| `go vet ./...` | OK |
| `go vet -tags integration ./...` | OK |
| `go test ./... -count=1`（Tier 1） | 全部 `ok`，无失败包 |
| `go test -tags integration ./internal/git/... -count=1` | 见下方「Tier 2 结果」 |
| `go test -tags integration ./internal/worker/runner/ -run 'Host\|Snapshot\|Mixed\|Sofa\|Symlink\|Tamper\|Gatekeeper' -count=1` | 见下方「Tier 2 结果」 |
| `go test -tags integration ./internal/cli/... -count=1` | 见下方「Tier 2 结果」 |

### Tier 2 结果（本轮实测）

| 命令 | 结果 |
| --- | --- |
| `go test -tags integration ./internal/git/... -count=1` | `ok github.com/lonegunmanb/sofa/internal/git 0.734s` |
| `go test -tags integration ./internal/worker/runner/ -run 'Host\|Snapshot\|Mixed\|Sofa\|Symlink\|Tamper\|Gatekeeper' -skip 'BundleMount\|Podman\|EndToEndGit\|MergeCandidate' -count=1` | `ok … 9.583s`，31 个 `--- PASS`；其中本轮三项回归：`TestWorkerRunnerHostQCSymlinkEscapeIsTamperIntegration` (2.88s)、`TestWorkerRunnerHostQCGatekeeperTamperPrecedesGatekeeperOutcome`、`TestPrepareSessionSkillsHostModeResolvesSymlinkedAncestors`；另有 `TestWorkerRunnerHostQCGatekeeperMutationWithCleanTreeIntegration` (2.91s)、`TestWorkerRunnerMixedRuntimeQCSeesWorkState`、`TestSnapshotHostWorkspaceHandlesSymlinks` 等 |
| 同一选择器**不加** `-skip` | `TestWorkerRunnerBundleMountSkillStagingAndGatekeeperIntegration` FAIL：`exec: "podman": executable file not found in $PATH`（环境缺失，见 §5） |
| `go test -tags integration ./internal/cli/... -count=1` | `ok … 0.081s`；`TestSofaServerDevHostRuntimeEndToEndIntegration` **SKIP**、`TestSofaServerDevAndCLIEndToEndIntegration` **SKIP**（分别因缺 `daprd` / `podman`）；其余 CLI 用例全部 PASS |

### 本轮 RED 复现（逐字保留）

```
# QC-010（禁用 verifySourceUnchanged）
RED PROBE: err=<nil> status=succeeded commit="8a4f4c3e…"
RED PROBE: pushed work branch="8a4f4c3e…  refs/heads/sofa/work/run-redprobe/worker_symlink_…"
RED PROBE: published feature.txt="qc-tampered"
RED PROBE: main base.txt="base"
--- FAIL: TestWorkerRunnerHostQCSymlinkEscapeIsTamperIntegration  Error: An error is expected but got nil.

# QC-012（禁用 verifyHostSkillContainment）
An error is expected but got nil.

# QC-011（校验重新移回 gkFail 处理之后）
- error 分支返回 runtime error 而非冻结篡改错误
- rework / failure 分支多跑一轮 Work
- exhausted fallback 分支发布 artifact 并 err == nil
```

## 5. 环境受限 / 未执行通过（**不**计入已验证）

| 用例 | 原因 |
| --- | --- |
| `TestSofaServerDevHostRuntimeEndToEndIntegration`（**skip**） | 本轮环境无 `daprd`（`~/.dapr/bin` 不存在），测试以 `daprd is required to run sofa server --dev` 自行跳过。上一轮曾记录一次带 Dapr 的 PASS，**本轮无法复现，故不作为本轮结论**。该测试所覆盖的 CLI 装配另有 Tier 1 覆盖：`TestDispatchEngineRouting`、`TestDispatchSessionLauncherRoutesHostAndContainer`、`internal/cli/dev_engine_test.go` |
| `TestSofaServerDevAndCLIEndToEndIntegration` | 无 `podman` |
| `TestWorkerRunner{EndToEndGitPodmanAndBlobStore,WithExternalCopilotPluginPodman,WithExternalAntigravityPluginPodman,CrossEpochDivergedWorkBranchRepublishGit,BundleMountSkillStagingAndGatekeeper}` 及 `TestExecuteMergeCandidateEndToEndGitAndPodmanIntegration` | 无 `podman` |
| `TestPodmanContainerRunnerAutoMTLSAndZeroSecretEnv`、`TestMergeActor_RealDaprGitAndPodmanSerialIntegration` | 无 `podman` / 无 Dapr 运行时 |
| `TestS3StoreIntegrationMinistackMultipartAndIsolation` | 无 MinIO / `podman` |
| `TestOperatorAndRunActor_RealDaprRestartRecoveryAcrossEpochTakeover` | 宿主以 `-c safe.bareRepository=explicit` 调用 Git，裸仓库路径直接 `rev-parse` 失败（与本 slice 无关） |

## 6. 已修复但未在本环境端到端证明的保证

- **Dapr 后端 CLI E2E**：`sofa server --dev` → `apply` → 宿主 Work → 隔离 gatekeeper + LLM QC →
  发布 → 删除的完整链路本轮未执行（无 `daprd`）。其中的宿主 Work/QC 与隔离语义由
  `internal/worker/runner` 的真实 Git 集成测试覆盖，CLI 装配由 Tier 1 覆盖。
- **容器 ↔ 宿主混合**：两个方向的字节级状态搬运已由 `TestWorkerRunnerMixedRuntimeQCSeesWorkState`
  在 Tier 1（mock 引擎）下证明；真实 Podman 的真实容器路径本轮未执行。
- **并发 QC 轮次**之间的交互。
- 嵌套 `.git` **仓库**的超出条目级快照的行为（嵌套仓库被当作普通文件/目录快照）。
- Windows 宿主实机行为（`hostPlatform` / `normalizeHostArch` 有单元测试，无 Windows E2E）。
- 符号链接逃逸检出需要 POSIX 宿主；无符号链接支持的平台未验证。

## 7. 与冻结契约的一致性

- 未重实现任何 `golden` 能力：无 HCL 块注册、`gohcl` 解码、元属性/元嵌套块过滤、`variable`/`locals`、
  DAG 顶点/边或拓扑遍历改动。
- `plugins/**` 未写入（只读挂载，见 039 总结）。
- 容器模式路径（`/.sofa/...`、`/workspace`、mount 布局、podman 引擎、prompt 构建）保持字节不变；
  所有宿主分支均由 `sandbox.Runtime == host` 或 `ExecutorOptions.HostMode` 门控。本轮新增的
  `verifyIsolation` / `verifySourceUnchanged` / `verifyHostSkillContainment` 全部位于宿主分支内，
  容器模式调用不到。
