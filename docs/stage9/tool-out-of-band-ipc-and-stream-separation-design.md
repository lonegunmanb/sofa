# sofa 自定义工具带外控制信道与标准流日志物理分离总体架构及安全规格书

## 1. 架构目标与设计边界

本规格书作为阶段九（Stage 9）**Track C（自定义工具控制流/日志流物理分离与沙箱跨界安全加固轨道，切片 `133`–`134`）** 的上位架构真源，解决 `go_tool` 与 `external_tool` 在容器/宿主机执行时**结构化控制返回值与 `stdout`/`stderr` 终端杂乱输出耦合**的痛点，并针对“不可信沙箱子进程 → 可信宿主机 `sofa-worker`”跨信任域文件读取与实时日志推送建立工业级纵深安全防线。

### 1.1 现状痛点与 Dagster Pipes 借鉴边界

在主仓既有实现中：
1. **Agent Harness 主会话（已完成物理分离）**：容器内 `sofa-harness-*` 插件已通过 `/.sofa/plugin/harness.sock`（Linux UDS）或本地回环 TCP 端口上的 `AutoMTLS` gRPC `RunTurn` 双向流回传协议动作（`sofa_checkpoint`、`sofa_post_message`、`sofa_ask_human` 等）与结构化 `SessionEvent`，插件进程级杂乱 `stderr` 由 `pluginLogSink` 独立落盘限流，**零 `stdout` 解析**。
2. **自定义工具 `go_tool` / `external_tool`（尚存流耦合与 OOM 隐患）**：
   - `internal/tool/runtime/executor.go` 通过 `podman exec -i`（或 `RunOnce` / `HostEngine.Exec`）从 `stdin` 喂入参数 JSON，并调用 `parseSingleJSONValue(stdout)` **强制把整个 `stdout` 作为唯一 JSON 值严格解析**；一旦 `go_tool` 内调用的子命令或 `external_tool` 包装的测试脚本顺手往 `stdout` 打出一行进度条、ANSI 控制符或普通日志，即报 `unexpected trailing tokens after JSON value` 崩溃；
   - `PodmanEngine.Exec`、`HostEngine.Exec` 与 `OneShotContainerRunner.RunOnce` 当前使用**无界 `bytes.Buffer`** 一次性缓存全部 `stdout`/`stderr`：既无法在工具长耗时执行期间向前端 `LogTable` 实时推送进度日志，也存在恶意/异常工具持续输出 `cat /dev/zero` 撑爆 `sofa-worker` 内存触发 OOM Panic 的安全漏洞。

### 1.2 为什么采用「工作区外独立挂载卷 + `SOFA_TOOL_RESULT_PATH`」而非 `fd 3` 额外文件描述符？

Dagster Pipes 同时定义了管道 FD 模式与挂载文件信道模式。在 `sofa` 支持的全部跨平台运行拓扑中：
- `podman exec -i` / `docker exec -i`（尤其在 Windows 与 macOS 的 **Podman Machine 跨虚拟机 SSH/API 隧道**下）仅转发 `0/1/2`（`stdin`/`stdout`/`stderr`），宿主机 `os/exec.Cmd.ExtraFiles` 传入的 `fd 3` **无法穿透容器守护进程边界进入容器内子进程**；
- `external_tool` 面向任意 Shell / Python / Node 测试与校验脚本，容器基础镜像未必预装 `socat` 或 Unix Socket 客户端，而向环境变量 `$SOFA_TOOL_RESULT_PATH` 指向的常规文件路径写 JSON 在任何语言与极简镜像中均零依赖可用；
- 将信道目录挂载在 **`/workspace` 之外**（容器内 `/.sofa/tool-ipc/...`），可确保在只读工作区（如 `QC` 会话的 `/workspace:ro`、`worker` 的 `writable_paths = []`）下照常可写，且**绝不污染 Git 工作树、`git status` 或 `require_clean_worktree` 门禁**。

### 1.3 严格边界与零侵入红线（NON-NEGOTIABLE）

1. **零控制面 Actor 侵入 & 零前端代码改动**：本轨道仅涉及沙箱、脱敏与工具执行平面（`internal/redact`、`internal/sandbox/runtime`、`internal/tool/runtime`、`internal/action/runtime`、`internal/trap/runtime`、`internal/session`、`internal/worker/runner`、`internal/worker/daemon`），**严禁触碰 `internal/actor/*`、`internal/protocol/*`、`wontonsched`、`harness.proto` 或 `web/*`**，与 Track A（`122`–`129`）和 Track B（`130`–`132`）完全正交、零前置依赖。
2. **零接口签名破坏（保护 `ToolExecFactory` 与宿主机 GPU 租约隔离）**：保持 `ContainerExecFunc`、`WorkerRunnerDeps.ToolExecFactory`、`ContainerRunResult`、`ActionContainerExecFunc` 与 `withHostDeviceEnv` 的函数签名 100% 不变——截断检测通过 `4 MiB + 1` 字节捕获上限判定，实时流 Writer 通过 `execCtx` 透传，绝不绕过宿主机 `CUDA_VISIBLE_DEVICES` 租约注入。
3. **零 HCL 语法变更与零 `golden` 重复实现**：不新增任何 HCL 块或属性，不触碰 `internal/config` / `internal/planner`；存量所有 `.sofa.hcl` 中的 `go_tool` 与纯 `stdin -> stdout` `external_tool` **一行不改 100% 向后兼容**。
4. **跨四大执行拓扑行为 100% 同构**：
   - 共享节点长驻容器（`NodeContainerSpec` 下的 `work` 轮次与 `qc` 轮次）；
   - 单会话容器（`ContainerSessionLauncher`）；
   - 后置动作与探针单次容器（`action "tool"` 与复用其底座的 `trap "probe"`，`OneShotContainerRunner.RunOnce`）；
   - 宿主机直跑沙箱（`sandbox.runtime = "host"`，`HostEngine.Exec`）。

---

## 2. 威胁模型与八重纵深安全防线（NON-NEGOTIABLE）

带外结果目录是由**不可信/半可信沙箱进程写入、可信宿主机 `sofa-worker` 进程读取**的跨信任边界接口。实现必须逐条落实以下八重机械安全门禁，**严禁使用裸 `os.ReadFile(hostPath)` 或无界 `bytes.Buffer`**：

### 防线 1：内核级根目录囚禁与防符号链接/硬链接逃逸（`os.OpenRoot` + `O_NOFOLLOW` + `Nlink == 1`）
- **攻击向量**：容器内（或 `host` 沙箱内）恶意工具将 `$SOFA_TOOL_RESULT_PATH`（或其父子目录 `call-<token>`）替换为指向宿主机敏感文件（如 `/etc/shadow`、`~/.ssh/id_rsa`、`~/.aws/credentials`）的相对/绝对符号链接或同卷硬链接别名，企图诱使宿主机 `sofa-worker` 读取该文件并将内容或报错片段回显给大模型。
- **强制防御**：
  1. 宿主机侧所有目录创建、元数据检查、文件打开与清理，**必须全程通过 Go 1.27 标准库 `os.OpenRoot(hostToolIPCDir)`**（及二级 `callRoot, err := root.OpenRoot(callDirName)`）执行，由操作系统内核（Linux `openat2` `RESOLVE_BENEATH` / Windows 句柄路径约束）阻断一切越界路径解析；
  2. 打开前必须先执行 `root.Lstat(callDirName)`（断言 `Mode()&os.ModeSymlink == 0 && IsDir()`）与 `callRoot.Lstat("result.json")`（断言 `Mode()&os.ModeSymlink == 0 && Mode().IsRegular()`），发现符号链接立即 Fail-Closed 拒绝；
  3. Unix 平台（`!windows`）打开结果文件时必须额外传入 **`os.O_RDONLY | syscall.O_NOFOLLOW | syscall.O_NONBLOCK`**，彻底封死共享容器内后台残留进程在 `Lstat` 与 `OpenFile` 之间高频竞态 `unlink` + `symlink`（TOCTOU）的窗口；
  4. 打开后在 Unix 平台对 `f.Stat()` 返回的 `st.Sys().(*syscall.Stat_t)` 强制校验 **`uint64(st.Nlink) != 1`**（统一强转 `uint64` 兼容 `linux/amd64` `uint64`、`linux/arm64` `uint32` 与 `darwin/arm64` `uint16`），一并拦截 `Nlink > 1` 同卷硬链接别名与 `Nlink == 0` 并发 `unlink` 竞态。

### 防线 2：命名管道（FIFO）/ Socket / 设备节点防永久挂死（`Lstat` + `O_NONBLOCK` + 双重 `Stat`）
- **攻击向量**：恶意工具执行 `mkfifo "$SOFA_TOOL_RESULT_PATH"` 后以 `exit 0` 退出。在 POSIX 系统中，若宿主机对无写端的 FIFO 直接调用阻塞式 `open(O_RDONLY)`，内核会在 `open()` 系统调用处**永久挂起**（此时容器子进程已退出，工具超时 `execCtx` 已结束，直接卡死宿主机 Worker 协程造成 DoS）。
- **强制防御**：
  1. `Lstat` 阶段发现 `!info.Mode().IsRegular()`（含 FIFO、Unix Socket、字符/块设备、目录）立即拒绝，**绝不调用 `Open`**；
  2. Unix 平台 `OpenFile` 强制携带 `syscall.O_NONBLOCK`，即使遭遇极端 TOCTOU 竞态替换为 FIFO 也绝不在内核 `open()` 阻塞；打开文件描述符后立即二次校验 `f.Stat()` 的 `Mode().IsRegular()`。

### 防线 3：`work` ↔ `qc` 跨角色隔离、`128-bit` 随机单次目录与非 root / Rootless Podman 兼容权限模型
- **攻击向量与跨运行时约束**：
  - 共享节点容器中 `work` 与 `qc` 共用同一容器实例：若共享同一 IPC 目录或可预测文件名，`work` 可预植伪造裁决篡改 `qc`；或 `work` 对 `/.sofa/tool-ipc/qc` 执行 `chmod 0000` 引发跨轮次 DoS；
  - 另一方面，若将容器挂载点与 `result.json` 粗暴设为 `0700`/`0600`，在 **非 root 容器镜像**（如 `node:22` `UID 1000`、Distroless `UID 65532`）下容器进程写不进 `0700` 目录，且在 **Linux Rootless Podman** 下容器非 root 进程映射为宿主机 subuid（如 `100999`），其写出的 `0600` 文件会导致宿主机普通用户 `sofa-worker`（无 `CAP_DAC_OVERRIDE`）读取报 `EACCES` 死锁！
- **强制防御（分层权限模型）**：
  1. **宿主机多租户隔离靠未挂载的外层 `0700` 父目录**：
     - `WorkerRunner` 的 `<execRoot>` 与 `<execRoot>/tool-ipc` 保持 `0700`；`action "tool"` 创建外层 `0700` 目录 `outerDir`，仅将内层子目录 `filepath.Join(outerDir, "ipc")` 挂载到容器 `/.sofa/tool-ipc`；
     - **`HostMode` 专属 Windows DACL**：仅在 **`sandbox.runtime = "host"`（`HostMode == true`）** 下对 Windows 宿主机私有 IPC 根目录复用 `D:P(A;;FA;;;<CurrentUserSID>)` `PROTECTED_DACL` 隔离（因 `os.Chmod(0o700)` 在 Windows 上为空操作）；**严禁**对容器模式（`!HostMode`）挂载父目录套用 `PROTECTED_DACL`，避免剥离 `NT AUTHORITY\SYSTEM` 导致 Windows Docker Desktop / Hyper-V 挂载代理报 `ACCESS_DENIED`！
  2. **容器可见挂载层精细赋权（显式 `Chmod` 抵消 Unix `umask 0022`）**：
     - 容器挂载根（`/.sofa/tool-ipc`、`/.sofa/tool-ipc/work`、`/.sofa/tool-ipc/qc`）创建后显式 `Chmod(0o711)`（`drwx--x--x`：允许任意非 root 容器 UID 凭精确路径穿越，但**禁止 `ls` 枚举其他随机 `call-<32-hex>` 目录名，且禁止非 root 进程向角色根写入或 `chmod`**）；
     - 每次调用使用 `crypto/rand` 生成 `128-bit` 目录 `call-<32-hex>`：容器模式下 `Mkdir` 后**必须显式 `root.Chmod(callDirName, 0o777)`**（抵消默认 `umask 0022` 掩码，确保非 root 镜像 `UID 1000` 可写），`HostMode` 下保持 `0700`；
     - `GenerateGoToolWrapper` 写带外文件时显式 `Chmod(0o644)`（受外层 `0700` 宿主机父目录保护，多租户仍零泄漏，且 Rootless Podman 宿主机非特权进程可正常读取并 `unlink`）。
  3. **轮前递归恢复权限清扫 + 即时销毁**：
     - 每次 `Executor.Invoke` 结束通过 `defer ch.Close()` 无条件执行 `root.RemoveAll(callDirName)`；
     - 每轮 Work/QC 启动前调用 `toolruntime.ScrubToolIPCDir(hostDir, mountPerm)`：先恢复 `hostDir` 权限，再对非符号链接子目录递归 `Chmod(0o700)` 后删除全部条目（防 `work` 轮次 `chmod 0000` 跨轮次 DoS），最后恢复 `hostDir` 为 `mountPerm`（容器 `0711` / Host `0700`），且调用方**必须 Fail-Closed 校验其返回错误**。

### 防线 4：Fail-Closed 存在性状态机与防 `chmod 0100`/半成品走私（Anti-Smuggling）
- **攻击向量**：工具写坏了 `$SOFA_TOOL_RESULT_PATH`（0 字节、遗留 `.tmp`、坏 JSON），或往 `call-<hex>` 写入杂物后执行 `chmod 0100 "$(dirname "$SOFA_TOOL_RESULT_PATH")"` 企图让 `Readdirnames` 报 `EACCES` 进而误判“空目录”回退走私 `stdout`；或非零退出码崩溃前写入了半截 `result.json`。
- **强制防御**：
  1. 调用前仅创建空目录 `call-<32-hex>`，**不预创建 `result.json`**；
  2. **非零退出码 / 执行错误一票否决**：只要 `execErr != nil || exitCode != 0`，无条件丢弃并销毁 `call-<32-hex>`，绝不读取 `result.json`；
  3. **零退出码严格二分**：
     - 仅当 `call-<32-hex>` 完好为常规目录、`result.json` 为 `fs.ErrNotExist`、**`callRoot.Open(".")` 与 `Readdirnames(2)` 均无错误（`rerr == nil || errors.Is(rerr, io.EOF)`）且返回 0 个条目**时，才允许平滑回退至存量 `stdout` 单值 JSON 解析；
     - 凡目录被篡改、读目录遇错（如 `chmod 0100` `EACCES`）、目录非空（含残留 `.tmp`）、`result.json` 为 0 字节/非常规文件/超限/非法 JSON，**一律返回 `usedChannel = true` 并 Fail-Closed 拒绝，严禁回退 `stdout`**！

### 防线 5：双端内存硬上限（`4 MiB` OOM 防护）与实时流批处理双上限熔断（`2 MiB` / `2048` 事件）
- **攻击向量**：工具向 `$SOFA_TOOL_RESULT_PATH` 或 `stdout`/`stderr` 倾倒数 GB 数据撑爆 `sofa-worker` 内存，或通过 `yes ""` 输出海量空行绕过字节计费，在同步 `nodeLogPipeline.Emit` → `PubSub.PublishEvent` 路径上引发百万级 RPC 洪泛 DoS。
- **强制防御**：
  1. **带外结果文件 `4 MiB` 三重门禁**：默认 `DefaultMaxToolResultBytes = 4 << 20`，依次在 `Lstat`、`f.Stat()` 及 **`io.LimitReader(f, maxBytes+1)`** 卡死；
  2. **标准流 `4 MiB + 1` 有界捕获（`cappedBuffer`）**：将 `PodmanEngine.Exec`、`HostEngine.Exec` 与 `OneShotContainerRunner.RunOnce` 的无界 `bytes.Buffer` 替换为上限 **`DefaultMaxCapturedStdioBytes + 1`（`4 MiB + 1` 字节）** 的 `cappedBuffer`——既保证 `Write` 恒返 `len(p), nil` 不中断子进程，又使 `Executor` 无需修改任何 `ContainerExecFunc` 签名即可通过 `len(stdout) > DefaultMaxCapturedStdioBytes` 精确判定回退 `stdout` 是否超限；
  3. **实时日志流批内合并 + 双上限熔断（切片 `134`）**：
     - 同一次 `Write(p)` 切出并逐行脱敏后的所有完整行，在不超过 `16 KiB`（`MaxStreamLineBytes`）的前提下**合并为单条带 `\n` 的多行事件**发射（对齐前端 `logStream.ts:178` 原生多行拆分，避免单次 `Read` 触发上万次同步 Dapr `PublishEvent` RPC）；
     - 共享 `streamBudget` 同时卡死 **`MaxStreamTotalBytes = 2 << 20`**（计入 `\n`，每条事件至少按实际非零字节扣减）与 **`MaxStreamEvents = 2048`**（防 `yes ""` 刷爆事件数与 ~630 MiB JSON 放大），任一触顶仅发 1 条带尾 `\n` 的截断提示并 `O(1)` 丢弃后续输出。

### 防线 6：保留环境变量命名空间锁死（`(?i)^SOFA_TOOL_`）与 `action "tool"` 工作区外隔离
- **攻击向量**：HCL 工具配置在 `Env`/`EnvRefs` 中声明 `SOFA_TOOL_RESULT_PATH`（或小写 `sofa_tool_result_path`）劫持路径，或宿主机父进程残留 `SOFA_TOOL_*` 渗透进子进程。
- **强制防御**：
  1. `toolruntime.Executor` 大小写不敏感拦截 `ToolBinding.Env` 与 `ToolBinding.EnvRefs` 中的全部 `(?i)^SOFA_TOOL_*` 键（`action "tool"` 既有 `tool_handler.go:40` 的 `toolActionReservedEnvPrefixes` 已在 `req.EnvVars` 层拦截整个 `(?i)^SOFA_` 前缀，保持不碰 `req.EnvRefs` 的存量契约；`trap "probe"` 既有 `SOFA_*` 拦截保持不变）；
  2. `sandboxruntime.SanitizeHostBaseEnv` 大小写不敏感剥离父进程继承的 `SOFA_TOOL_*`；
  3. `Executor` 在环境构造前确保 `env` Map 非 `nil`（防止容器态 `go_tool` 写 `nil` Map Panic），并在最后写入可信 `env["SOFA_TOOL_RESULT_PATH"]`；
  4. `action "tool"` 的宿主机 IPC 临时根分配在 `req.WorkDir` 之外，绝不暴露于容器 `/workspace`。

### 防线 7：全路径统一 `internal/redact` 脱敏（兼容 `[REDACTED]` + `8 KiB` 防切碎安全切块）与零宿主机路径暴露
- **攻击向量**：① 长 JWT（800–2048 字节，经 Base64/URL 编码后可达 3–4 KiB）、多行 PEM 私钥、或节点级 `sensitive = true` HCL 输入变量在流式 `16 KiB` 切块边界被拦腰劈断，绕过脱敏明文泄漏；② IPC 报错（含 `openPerCallResultChannel` 失败）将宿主机真实临时目录路径暴露给不可信模型。
- **强制防御**：
  1. **错误诊断双层脱敏（兼容存量测试与 `trap "probe"` 分类器）**：`Executor.Invoke` 统一为 `go_tool` 与 `external_tool` 收集 `EnvRefs` 密钥，错误文本**先经 `redactSecrets`（保留存量 `"[REDACTED]"` 占位符与 `probe_handler.go:403` 3 字节最小长度契约）再叠 `Redactor.Scrub`（补齐 Base64/URL/多行 PEM 与节点级 `sensitive` 变量）**；
  2. **零宿主机路径泄露**：`openPerCallResultChannel` 与 `ReadResult` 的**全部**错误文案一律使用抽象逻辑名（如 `"SOFA_TOOL_RESULT_PATH ..."`），绝不包装携带 `hostRootDir` 的原始 `*os.PathError`；
  3. **`internal/redact` 内聚 `ScrubStreamChunk` 数学安全切块（切片 `134`）**：
     - `WorkerRunner` 将已有的 `SecretRedactorFromContext(ctx)` 传入 `ExecutorOptions.Redactor`，与本次工具 `EnvRefs` 合并构造当次流式 `*redact.Redactor`；
     - `maxHoldback = min(r.MaxPatternLen()-1, 8192)`（`MaxStreamLineBytes / 2`，完整覆盖编码膨胀后的 2–4 KiB JWT 与 PEM）；
     - 切块永远在**原始字节 `raw`** 上计算安全切分点（绝不对已替换缩短后的 `scrubbed` 做 `len(scrubbed) - holdback` 负索引切片，也绝不把 `"[redacted]"` 写回原始缓冲！），UTF-8 边界回退严格限定 `k ∈ [1, 3]` 且仅在确属合法跨界多字节字符时回退（杜绝二进制 `0x80` 死循环），慢路径跨界时沿 `patterns` 从 `0` 左向右贪心步进与 `strings.Replacer` 100% 同构。

### 防线 8：孤儿孙进程占管防挂死（统一 `WaitDelay = 2s`）
- **强制防御**：在 `PodmanEngine` 的 `execCommandRunner`（含流式执行）、`HostEngine.Exec`/`ExecStream` 与 `OneShotContainerRunner` 中统一设置 `cmd.WaitDelay = 2 * time.Second`，确保主进程退出或超时取消后最多 2 秒必然回收 I/O 管道协程。

---

## 3. 带外结果信道协议与全拓扑挂载映射

### 3.1 全拓扑路径与权限映射总表

| 执行场景 | 宿主机外层父目录 | 容器挂载点（宿主机/容器权限） | 注入工具进程的 `SOFA_TOOL_RESULT_PATH` |
| :--- | :--- | :--- | :--- |
| **共享节点容器 — `work` 轮次** | `<execRoot>/tool-ipc` (`0700`) | `<execRoot>/tool-ipc/work` → `/.sofa/tool-ipc/work:rw` (`0711`，轮前清扫) | `/.sofa/tool-ipc/work/call-<32-hex>/result.json`（子目录 `0777`） |
| **共享节点容器 — `qc` 轮次** | `<execRoot>/tool-ipc` (`0700`) | `<execRoot>/tool-ipc/qc` → `/.sofa/tool-ipc/qc:rw` (`0711`，轮前清扫) | `/.sofa/tool-ipc/qc/call-<32-hex>/result.json`（子目录 `0777`） |
| **单会话容器（`ContainerSessionLauncher`）** | `<execRoot>/tool-ipc` (`0700`) | `<execRoot>/tool-ipc/{work\|qc}` → `/.sofa/tool-ipc:rw` (`0711`) | `/.sofa/tool-ipc/call-<32-hex>/result.json`（子目录 `0777`） |
| **`action "tool"` / `trap "probe"`（容器模式）** | `outerDir`（`req.WorkDir` 外，`0700`） | `<outerDir>/ipc` → `/.sofa/tool-ipc:rw` (`0711`) | `/.sofa/tool-ipc/call-<32-hex>/result.json`（子目录 `0777`） |
| **`sandbox.runtime = "host"`（所有场景）** | `HostToolIPCDir` 或自动临时根（`0700` + Windows `PROTECTED_DACL`） | 无容器挂载 | `<hostRoot>/call-<32-hex>/result.json`（子目录 `0700`） |

> **向后兼容测试桩约定**：当 `!HostMode && HostToolIPCDir == ""` 时（纯内存桩单测），`openPerCallResultChannel` 返回 `(nil, nil)` 且 `ReadResult()`/`Close()` 均为安全空操作，不注入 `SOFA_TOOL_RESULT_PATH`，保持所有存量纯内存桩单测零回归。

### 3.2 `go_tool` 包装器原子落盘契约（`GenerateGoToolWrapper`）

1. 当 `_sofaos.Getenv("SOFA_TOOL_RESULT_PATH")` 非空时：`_sofajson.Marshal(resp)` 追加 `'\n'` → 同目录 `_sofaos.CreateTemp(dir, ".result-*.tmp")` → 显式 **`_tmpFile.Chmod(0o644)`**（受外层 `0700` 保护且兼容 Rootless Podman 非 root subuid 宿主机读取）→ 全量写入并 `Close()` → `_sofaos.Rename(tmpName, resultPath)`；任一步骤失败均删除临时文件并向 `os.Stderr` 报错后 `os.Exit(1)`；
2. 当 `SOFA_TOOL_RESULT_PATH` 为空时：保持向 `_sofaos.Stdout` 编码输出 JSON。

### 3.3 消费端 Fail-Closed 决策矩阵

| `execErr` / `exitCode` | `call-<32-hex>` 及 `result.json` 状态 | `Executor.Invoke` 行为 |
| :--- | :--- | :--- |
| `execErr != nil` 或 `exitCode != 0` | 任意状态 | **执行失败**：立即销毁 `call-<32-hex>`，绝不读取 `result.json`，按双层脱敏后的 `stderr`（空则取 `stdout`）报错 |
| `exitCode == 0` | `call-<32-hex>` 缺失、被替换或权限篡改（如 `chmod 0100` 致 `Open(".")`/`Readdirnames` 报 `EACCES`） | **Fail-Closed 拒绝**：报带外结果目录被篡改，**绝不回退 `stdout`** |
| `exitCode == 0` | `result.json` 为符号链接、FIFO、Socket、设备节点、目录或 Unix `uint64(Nlink) != 1` | **Fail-Closed 拒绝**：无阻塞拒绝非常规/硬链接文件，**绝不回退 `stdout`** |
| `exitCode == 0` | `result.json` 大小 `> MaxResultBytes`（默认 `4 MiB`） | **Fail-Closed 拒绝**：`LimitReader` 在 `4 MiB + 1` 截停报超限，**绝不回退 `stdout`** |
| `exitCode == 0` | `result.json` 为 `0` 字节、非法 JSON、多值尾随垃圾，或 `result.json` 缺失但目录内残留 `.tmp`/其他文件 | **Fail-Closed 拒绝**：报严格 JSON/不完整写入错误，**绝不回退 `stdout`** |
| `exitCode == 0` | `result.json` 为 `<= 4 MiB` 常规文件（`Nlink == 1`）且含唯一合法 JSON 值 | **带外信道成功提取**：完全忽略 `stdout` 杂音，继续执行 `cty` 类型、`quote_paths` 与 `postcondition` 校验 |
| `exitCode == 0` | `result.json` 不存在且 `call-<32-hex>` 目录经无错读取确认完全为空 | **存量兼容回退**：校验 `len(stdout) <= DefaultMaxCapturedStdioBytes` 后走存量 `stdout` 解析（超 `4 MiB` 则报超限失败） |

---

## 4. 自定义工具标准流实时脱敏日志流与会话观测协同（切片 `134`）

1. **零签名破坏的流式通道（`StreamingEngine` + `ctx` 透传）**：
   - 在 `internal/sandbox/runtime` 新增可选接口 `StreamingEngine`（`ExecStream`）与上下文传递函数 `WithExecOutputStreams(ctx, stdoutW, stderrW)`；
   - `NewPodmanContainerExec` 内部检查 `engine.(StreamingEngine)` 与 `ExecOutputStreamsFromContext(ctx)`，命中时走 `ExecStream`（经 `io.MultiWriter` 同时写入 `4 MiB + 1` `cappedBuffer` 与流式 `Writer`），**无需修改 `ToolExecFactory`、`cli/` 或 `withHostDeviceEnv`**，宿主机 GPU 隔离 100% 原样保留。
2. **对齐前端 `DELTA_KINDS` 契约与批内合并防 RPC 洪泛**：
   - `web/src/lib/logStream.ts:20-25,178-192` 将 `'tool_shell_output'` 归为 `DELTA_KINDS`，仅在 `text` 含 `\n` 时闭合当前行。因此：
     - 完整行（遇 `\n` 或独立 `\r`）、非空 `Flush()` 尾部与截断提示**末尾必须带 `"\n"`**；
     - 单次 `Write(p)` 内切出的多条完整行（≤ `16 KiB`）合并为单条多行事件发射，消除逐行同步 Dapr `PublishEvent` RPC 放大；
     - 仅无换行超 `16 KiB` 强制切块（行未结束）省略尾 `"\n"`，让前端自动无缝拼接后续块。
3. **Work & QC 双阶段对称接入与看门狗职责澄清**：
   - `RunWorkPhase` 与 **`RunQCPhase`**（修复 `runner.go:315-318` 原先未向 `GateController` 注入 `OnEvent` 的遗漏）均通过 `forwardEvent` → `stampSessionEvent` 绑定 `GateController.onEvent`；
   - `GateController.EmitToolOutput(callID, toolName, text)` 同步推进 `g.TouchActivity()` 并发射 `EventToolShellOutput` 至 `nodeLogPipeline.Emit`（注：在 `watchdog.go:251-254` 中，`ActiveHostToolCalls() > 0` 本已豁免运行中宿主工具被 `StallWatchdog` 误杀，自定义工具超时由 `ToolBinding.Timeout` 负责；`TouchActivity()` 用于实时推进 `gates.LastActivity()` 观测时间戳，并在 `g.onEvent` 上直接流式推送前端）。

---

## 5. 全量切片拆分总表（`133`–`134`）

| 切片编号 | 蓝图文档 | 核心目录 / 文件范围 | 前置依赖 | 核心交付物 |
| :---: | :--- | :--- | :---: | :--- |
| **`133`** | [133-tool-result-ipc-and-security-fencing.md](./133-tool-result-ipc-and-security-fencing.md) | `internal/sandbox/runtime/{spec,capped_buffer,podman,host}.go`<br/>`internal/tool/runtime/{ipc*,compiler,executor}.go`<br/>`internal/action/runtime/tool_handler.go`<br/>`internal/trap/runtime/probe_handler*.go`<br/>`internal/worker/{runner,daemon}/...` | 无 | `/.sofa/tool-ipc`（外层 `0700` + 挂载 `0711` + `call-<32-hex>` `0777` + `go_tool` `0644`，Host 专属 Windows `PROTECTED_DACL`）、`4 MiB + 1` `cappedBuffer`、`os.OpenRoot` + `O_NOFOLLOW\|O_NONBLOCK` + `uint64(Nlink) != 1` + `4 MiB` `LimitReader`、`(?i)^SOFA_TOOL_` 锁死、双层脱敏、`trap "probe"` marker 与全拓扑打通 |
| **`134`** | [134-tool-stdio-live-log-streaming.md](./134-tool-stdio-live-log-streaming.md) | `internal/redact/redactor.go`<br/>`internal/sandbox/runtime/{spec,podman,host,dispatch}.go`<br/>`internal/tool/runtime/{stream,executor}.go`<br/>`internal/session/{gates,protocol_tools,runner}.go`<br/>`internal/worker/runner/worker_runner.go` | `133` | `redact.Redactor.{MaxPatternLen,ScrubStreamChunk}`（`8 KiB` 滑窗 + UTF-8 有界回退 + 贪心对齐慢路径）、`ctx` 透传 `StreamingEngine.ExecStream`（零破坏 `withHostDeviceEnv`）、批内合并 + `2 MiB`/`2048` 事件双熔断 + 带尾 `\n` 对齐 `logStream.ts`、Work & QC 双阶段 `EmitToolOutput` 与 `LastActivity()` 观测验证 |
