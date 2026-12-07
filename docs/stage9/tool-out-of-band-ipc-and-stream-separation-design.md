# sofa 自定义工具带外控制信道与标准流日志物理分离总体架构及安全规格书

## 1. 架构目标与设计边界

本规格书作为阶段九（Stage 9）**Track C（自定义工具控制流/日志流物理分离与沙箱跨界安全加固轨道，切片 `133`–`134`）** 的上位架构真源，解决 `go_tool` 与 `external_tool` 在容器/宿主机执行时**结构化控制返回值与 `stdout`/`stderr` 终端杂乱输出耦合**的痛点，并针对“不可信沙箱子进程 → 可信宿主机 `sofa-worker`”跨信任域文件读取建立工业级纵深安全防线。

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

1. **零控制面 Actor 侵入**：本轨道仅涉及沙箱与工具执行平面（`internal/sandbox/runtime`、`internal/tool/runtime`、`internal/action/runtime`、`internal/session`、`internal/worker/runner`、`internal/worker/daemon`），**严禁触碰 `internal/actor/*`、`internal/protocol/*`、`wontonsched` 或 `harness.proto`**，与 Track A（`122`–`129`）和 Track B（`130`–`132`）完全正交、零前置依赖。
2. **零 HCL 语法变更与零 `golden` 重复实现**：不新增任何 HCL 块或属性，不触碰 `internal/config` / `internal/planner`；存量所有 `.sofa.hcl` 中的 `go_tool` 与纯 `stdin -> stdout` `external_tool` **一行不改 100% 向后兼容**。
3. **跨四大执行拓扑行为 100% 同构**：
   - 共享节点长驻容器（`NodeContainerSpec` 下的 `work` 轮次与 `qc` 轮次）；
   - 单会话容器（`ContainerSessionLauncher`）；
   - 后置动作与探针单次容器（`action "tool"` 与复用其底座的 `trap "probe"`，`OneShotContainerRunner.RunOnce`）；
   - 宿主机直跑沙箱（`sandbox.runtime = "host"`，`HostEngine.Exec`）。

---

## 2. 威胁模型与八重纵深安全防线（NON-NEGOTIABLE）

带外结果目录是由**不可信/半可信沙箱进程写入、可信宿主机 `sofa-worker` 进程读取**的跨信任边界接口。实现必须逐条落实以下八重机械安全门禁，**严禁使用裸 `os.ReadFile(hostPath)` 或无界 `bytes.Buffer`**：

### 防线 1：内核级根目录囚禁与防符号链接/硬链接逃逸（`os.OpenRoot` + `O_NOFOLLOW`）
- **攻击向量**：容器内（或 `host` 沙箱内）恶意工具将 `$SOFA_TOOL_RESULT_PATH`（或其父子目录 `call-<token>`）替换为指向宿主机敏感文件（如 `/etc/shadow`、`~/.ssh/id_rsa`、`~/.aws/credentials`）的相对/绝对符号链接，企图诱使宿主机 `sofa-worker` 读取该文件并将内容或报错片段回显给大模型。
- **强制防御**：
  1. 宿主机侧所有目录创建、元数据检查、文件打开与清理，**必须全程通过 Go 1.27 标准库 `os.OpenRoot(hostToolIPCDir)`**（及二级 `callRoot, err := root.OpenRoot(callDirName)`）执行，由操作系统内核（Linux `openat2` `RESOLVE_BENEATH` / Windows 句柄路径约束）阻断一切越界路径解析；
  2. 打开前必须先执行 `root.Lstat(callDirName)`（断言 `Mode()&os.ModeSymlink == 0 && IsDir()`）与 `root.Lstat(relResultPath)`（断言 `Mode()&os.ModeSymlink == 0 && Mode().IsRegular()`），发现符号链接立即 Fail-Closed 拒绝；
  3. Unix 平台（`!windows`）打开结果文件时必须额外传入 **`os.O_RDONLY | syscall.O_NOFOLLOW | syscall.O_NONBLOCK`**，彻底封死共享容器内后台残留进程在 `Lstat` 与 `OpenFile` 之间高频竞态 `unlink` + `symlink`（TOCTOU）的窗口；
  4. 容器模式下 `/.sofa/tool-ipc`（及 `work`/`qc` 子树）为独立 Bind Mount，由 Linux VFS 跨挂载点 `EXDEV` 原生阻断从 `/` 或 `/workspace` 创建跨卷硬链接。

### 防线 2：命名管道（FIFO）/ Socket / 设备节点防永久挂死（`Lstat` + `O_NONBLOCK` + 双重 `Stat`）
- **攻击向量**：恶意工具执行 `mkfifo "$SOFA_TOOL_RESULT_PATH"` 后以 `exit 0` 退出。在 POSIX 系统中，若宿主机对无写端的 FIFO 直接调用阻塞式 `open(O_RDONLY)`，内核会在 `open()` 系统调用处**永久挂起**（此时容器子进程已退出，工具超时 `execCtx` 已结束，直接卡死宿主机 Worker 协程造成 DoS）。
- **强制防御**：
  1. `Lstat` 阶段发现 `!info.Mode().IsRegular()`（含 FIFO、Unix Socket、字符/块设备、目录）立即拒绝，**绝不调用 `Open`**；
  2. Unix 平台 `OpenFile` 强制携带 `syscall.O_NONBLOCK`，即使遭遇极端 TOCTOU 竞态替换为 FIFO 也绝不在内核 `open()` 阻塞；打开文件描述符后立即二次校验 `f.Stat()` 的 `Mode().IsRegular()`。

### 防线 3：`work` ↔ `qc` 跨角色物理隔离与 `128-bit` 密码学随机单次子目录
- **攻击向量**：在单节点单 Epoch 共享长驻容器（`NodeContainerSpec`）中，`work` 与 `qc` 先后运行于同一容器实例。若两者共用同一 `/.sofa/tool-ipc` 挂载目录或使用可预测文件名（如 `result-1.json`），恶意或幻觉 `work` 会话可预先植入伪造结果文件，篡改后续 `qc` 校验工具的结构化裁决！
- **强制防御**：
  1. **角色物理分卷**：对齐既有 `WorkToolsDir`/`QCToolsDir` 与 `WorkSessionStoreDir`/`QCSessionStoreDir`，在 `NodeContainerSpec` 中为 `work` 与 `qc` 分配**两个完全独立的宿主机 `0700` 目录**，分别挂载至 `/.sofa/tool-ipc/work:rw` 与 `/.sofa/tool-ipc/qc:rw`；并在每轮启动前清空对应角色的宿主机 IPC 目录残留；
  2. **128-bit 不可预测单次目录**：每次工具调用在角色 IPC 根下使用 `crypto/rand` 生成 16 字节（32 位小写十六进制）随机子目录 `call-<32-hex>`（权限 `0700`），注入 `SOFA_TOOL_RESULT_PATH=<ipcRoot>/call-<32-hex>/result.json`；
  3. **即时销毁（Zero-Residue Scrubbing）**：`Executor.Invoke` 通过 `defer ch.Close()` 在**所有返回路径**（成功、模型业务拒绝、解析失败、超时取消）上无条件执行 `root.RemoveAll(callDirName)`，磁盘零敏感结果残留。

### 防线 4：Fail-Closed 存在性状态机与防半成品/双通道走私（Anti-Smuggling）
- **攻击向量**：工具写坏或截断了 `$SOFA_TOOL_RESULT_PATH`（例如 0 字节文件、原子写崩溃遗留 `result.json.tmp`、或者写了非法 JSON），但 `stdout` 碰巧（或被恶意输入诱导）打印了一段合法 JSON，若此时回退去解析 `stdout` 会导致未校验的终端回显被走私为可信返回值；反之，工具非零退出码崩溃前已写入的 `result.json` 若被采信会绕过错误门禁。
- **强制防御**：
  1. 调用前仅创建空目录 `call-<32-hex>`，**不预创建 `result.json`**；
  2. **非零退出码 / 执行错误一票否决**：只要 `execErr != nil || exitCode != 0`，无条件丢弃并销毁 `call-<32-hex>`，绝不读取 `result.json`；
  3. **零退出码下的严格二分规则**：
     - 仅当 `call-<32-hex>` 完好为常规目录、`result.json` 为 `fs.ErrNotExist` **且 `call-<32-hex>` 目录内无任何其他残留条目（如半成品 `.tmp` 文件）**时，才判定该工具未使用带外信道，平滑回退至存量 `stdout` 单值 JSON 解析；
     - 只要 `call-<32-hex>` 被篡改、`call-<32-hex>` 内存在任何文件（含 0 字节 `result.json`、残留 `.tmp`、符号链接、超限文件或非法/多值 JSON），**一律 Fail-Closed 报错失败，绝对禁止回退解析 `stdout`**！

### 防线 5：双端内存硬上限（4 MiB OOM 防护）与实时日志流洪泛熔断（2 MiB 预算）
- **攻击向量**：工具向 `$SOFA_TOOL_RESULT_PATH` 或 `stdout`/`stderr` 倾倒数 GB 数据（如 `dd if=/dev/zero` 或死循环 `yes`），企图 OOM 击穿 `sofa-worker` 或打爆 Dapr PubSub / WebSocket / `BlobStore`。
- **强制防御**：
  1. **带外结果文件 `4 MiB` 三重门禁**：默认 `DefaultMaxToolResultBytes = 4 << 20`（4 MiB），依次在 `Lstat`、`f.Stat()` 以及读取流 **`io.LimitReader(f, maxBytes+1)`** 三处卡死（即使容器内有并发写句柄在读取期间继续追加数据，`sofa-worker` 最多分配 `4 MiB + 1` 字节即立即报错熔断）；
  2. **标准流捕获缓冲区 `4 MiB` 有界截断（`cappedBuffer`）**：将 `PodmanEngine.Exec`、`HostEngine.Exec` 与 `OneShotContainerRunner.RunOnce` 中的无界 `bytes.Buffer` 全面替换为有界 `cappedBuffer`（上限 `DefaultMaxCapturedStdioBytes = 4 << 20`，记录 `StdoutTruncated` / `StderrTruncated` 标志：当走回退 `stdout` JSON 解析且 `StdoutTruncated == true` 时直接报超限错误，彻底消除无界内存增长）；
  3. **实时日志流单次调用 `2 MiB` 预算（切片 `134`）**：单行最大 `16 KiB`、单次工具调用累计实时推送上限 `2 MiB`，超限后仅追加一条 `[tool stdio stream truncated after 2 MiB]` 告警并停止向 `nodeLogPipeline` 发射后续流事件，保护 PubSub 与前端浏览器不卡死。

### 防线 6：保留环境变量命名空间锁死（`(?i)^SOFA_TOOL_`）与 `action "tool"` 工作区外隔离
- **攻击向量**：HCL 配置或上游变量在 `external_tool.env`、`env_refs`、`tool_use` 或 `action "tool"` 中声明 `SOFA_TOOL_RESULT_PATH=/workspace/hijack.json`（或小写 `sofa_tool_result_path`，在 Windows 大小写不敏感环境变量下劫持路径），或宿主机父进程环境残留 `SOFA_TOOL_*` 渗透进子进程。
- **强制防御**：
  1. 大小写不敏感保留前缀 **`SOFA_TOOL_`**：在 `toolruntime.Executor`（覆盖 `go_tool` 与 `external_tool` 的 `Env` 及 `EnvRefs`）和 `action/runtime/tool_handler.go`（`action "tool"` 的 `env_refs`；`trap "probe"` 既有 `SOFA_*` 拦截保持不变）中，凡用户声明匹配 `(?i)^SOFA_TOOL_` 的键名，在启动子进程前**立即校验拒绝**；
  2. `sandboxruntime.SanitizeHostBaseEnv` 无条件剥离宿主机继承环境中所有匹配 `(?i)^SOFA_TOOL_` 的键值；
  3. `Executor` 始终在环境构造的最后一步写入可信 `env["SOFA_TOOL_RESULT_PATH"]`；
  4. **`action "tool"` 挂载点防泄漏**：`action "tool"` 的宿主机 IPC 临时目录**必须分配在 `req.WorkDir` 之外**（独立 `os.MkdirTemp("", "sofa-action-tool-ipc-*")`），严禁放在 `req.WorkDir` 子目录内（因 `req.WorkDir` 会被挂载为容器 `/workspace`）。

### 防线 7：全路径密钥脱敏（含跨块边界防切碎滑窗脱敏）与零宿主机路径暴露
- **攻击向量**：① `go_tool` 或 `external_tool` 通过 `EnvRefs` 注入的敏感凭据出现在报错信息或实时 `stdout`/`stderr` 中，且在流式管道分块 `Read` 时恰好被切成两半绕过朴素字符串替换；② IPC 校验错误将宿主机临时目录真实路径（如 `C:\Users\...\Temp\...` 或 `/var/tmp/sofa-...`）暴露在 `TextResultForLLM` 中供不可信模型窥探宿主机目录结构。
- **强制防御**：
  1. `Executor.Invoke` 对 `go_tool` 与 `external_tool`（无论容器态还是 Host 态）统一收集 `EnvRefs` 物化出的全部 `secrets` 字面量，所有执行错误、IPC 文件校验错误、JSON 解析错误、Schema 校验错误一律经 `redactSecrets` 脱敏；
  2. IPC 错误文案统一使用逻辑名 `SOFA_TOOL_RESULT_PATH`（如 `"SOFA_TOOL_RESULT_PATH must not be a symbolic link"`），**严禁拼接宿主机侧 `hostRootDir` 路径**；
  3. 切片 `134` 实时流式日志组装器按 `\n`/`\r` 整行脱敏后再发射；当单行超 `16 KiB` 无换行被迫切块时，**必须保留 `min(maxSecretLen-1, 512)` 字节的尾部滑窗重叠区（Sliding Holdback Window）**，确保横跨任意 `Read` 或切块边界的密钥字面量 100% 被完整识别并替换为 `[REDACTED]`。

### 防线 8：孤儿孙进程占管防挂死（统一 `WaitDelay`）
- **攻击向量**：自定义工具派生后台孙进程未关闭继承的 `stdout`/`stderr` 管道便自行退出（或超时被取消），导致宿主机 `cmd.Wait()` 因管道写端未关闭而永久阻塞。
- **强制防御**：在 `PodmanEngine` 的 `execCommandRunner`（含流式执行器）、`HostEngine.Exec`/`ExecStream` 与 `OneShotContainerRunner` 中统一设置 `cmd.WaitDelay = 2 * time.Second`，确保主进程退出或 `ctx` 超时后最多 2 秒必然回收 I/O 协程并返回。

---

## 3. 带外结果信道协议与全拓扑挂载映射

### 3.1 全拓扑路径映射总表

| 执行场景 | 容器内挂载点（权限） | 宿主机侧目录生命周期 | 注入工具进程的 `SOFA_TOOL_RESULT_PATH` |
| :--- | :--- | :--- | :--- |
| **共享节点容器 — `work` 轮次** | `/.sofa/tool-ipc/work` (`rw`) | `<execRoot>/tool-ipc/work` (`0700`，每轮启动前清空，随 `execRoot` 销毁) | `/.sofa/tool-ipc/work/call-<32-hex>/result.json` |
| **共享节点容器 — `qc` 轮次** | `/.sofa/tool-ipc/qc` (`rw`) | `<execRoot>/tool-ipc/qc` (`0700`，与 `work` 物理隔离，每轮前清空) | `/.sofa/tool-ipc/qc/call-<32-hex>/result.json` |
| **单会话容器（`ContainerSessionLauncher`）** | `/.sofa/tool-ipc` (`rw`) | `<execRoot>/tool-ipc/{work\|qc}` (`0700`) | `/.sofa/tool-ipc/call-<32-hex>/result.json` |
| **`action "tool"` / `trap "probe"`（容器模式）** | `/.sofa/tool-ipc` (`rw`) | 独立于 `req.WorkDir` 之外的 `0700` 临时目录，单次尝试结束即 `RemoveAll` | `/.sofa/tool-ipc/call-<32-hex>/result.json` |
| **`sandbox.runtime = "host"`（所有场景）** | 无容器挂载 | 传入 `HostToolIPCDir`（`0700`）或未传时由 `Executor.Invoke` 自动创建单次 `0700` 临时根并 `defer RemoveAll` | `<hostToolIPCDir>/call-<32-hex>/result.json`（宿主机原生路径） |

> **向后兼容测试桩约定**：当 `!HostMode && HostToolIPCDir == ""` 时（例如纯内存单测直接向 `NewExecutor` 注入假 `ContainerExecFunc` 而不挂载宿主机文件系统），`openPerCallResultChannel` 返回 `nil` 且不注入 `SOFA_TOOL_RESULT_PATH`，无损保持所有既有内存桩单测 100% 原样通过。

### 3.2 `go_tool` 包装器原子落盘契约（`GenerateGoToolWrapper`）

`internal/tool/runtime/compiler.go` 生成的 `main()` 在完成 `Invoke(ctx, input)` 与 `ToolResponse[T]` 协议校验后：
1. 读取 `resultPath := _sofastrings.TrimSpace(_sofaos.Getenv("SOFA_TOOL_RESULT_PATH"))`；
2. 若 `resultPath != ""`：
   - 先用 `_sofajson.Marshal(resp)` 编码并追加 `'\n'`；
   - 在 `_sofafilepath.Dir(resultPath)` 同目录下调用 `_sofaos.CreateTemp(dir, ".result-*.tmp")` 创建临时文件，显式 `Chmod(0o600)`、全量写入并 `Close()`；
   - 调用 `_sofaos.Rename(tmpName, resultPath)` 原子替换目标文件（任何步骤失败均清理临时文件、向 `os.Stderr` 输出错误并 `os.Exit(1)`）；
3. 若 `resultPath == ""`：保持向 `_sofaos.Stdout` 输出 JSON（供独立命令行调试兼容）；
4. 由于 `computeToolCacheKey` 对完整 `wrappedSource` 计算 SHA-256，模板升级后既有工具编译缓存自动失效重编，用户 `.sofa.hcl` 中的 `go_tool` 源码**零修改即可随便使用 `fmt.Println` / `log.Printf` / 子进程标准输出**。

### 3.3 消费端 Fail-Closed 决策矩阵

| `execErr` / `exitCode` | `call-<32-hex>` 及 `result.json` 状态 | `Executor.Invoke` 行为 |
| :--- | :--- | :--- |
| `execErr != nil` 或 `exitCode != 0` | 任意状态（不存在、合法 JSON 或半成品） | **执行失败**：立即销毁 `call-<32-hex>`，绝不读取 `result.json`，按脱敏后的 `stderr`（空则取 `stdout`）回报错误 |
| `exitCode == 0` | `call-<32-hex>` 缺失、被替换为符号链接或非常规目录 | **Fail-Closed 拒绝**：报结果信道目录被篡改，**绝不回退 `stdout`** |
| `exitCode == 0` | `result.json` 为符号链接、FIFO、Socket、设备节点或目录 | **Fail-Closed 拒绝**：无阻塞拒绝非常规文件，**绝不回退 `stdout`** |
| `exitCode == 0` | `result.json` 大小 `> MaxResultBytes`（默认 `4 MiB`） | **Fail-Closed 拒绝**：`LimitReader` 在 `4 MiB + 1` 处截停并报超限错误，**绝不回退 `stdout`** |
| `exitCode == 0` | `result.json` 为 `0` 字节、非法 JSON 或含尾随多余 Token | **Fail-Closed 拒绝**：报严格 JSON 校验失败，**绝不回退 `stdout`** |
| `exitCode == 0` | `result.json` 不存在，但 `call-<32-hex>` 内残留其他条目（如未完成重命名的 `.tmp`） | **Fail-Closed 拒绝**：报带外结果写入不完整，**绝不回退 `stdout`** |
| `exitCode == 0` | `result.json` 为 `<= 4 MiB` 常规文件且含唯一合法 JSON 值 | **带外信道成功提取**：完全忽略 `stdout` 中的进度条/ANSI/杂音，继续执行 `cty` 类型、`quote_paths` 与 `postcondition` 校验 |
| `exitCode == 0` | `result.json` 不存在且 `call-<32-hex>` 目录完全为空 | **存量兼容回退**：校验 `StdoutTruncated == false` 后，按既有 `parseStrictGoToolResponse(stdout)` / `parseSingleJSONValue(stdout)` 解析 |

---

## 4. 自定义工具标准流实时脱敏日志流与 `StallWatchdog` 协同（切片 `134`）

在切片 `133` 将控制返回值彻底移出 `stdout` 后，切片 `134` 将自定义工具运行期间的 `stdout`/`stderr` 接入实时可观测管道：

1. **流式执行扩展（向后兼容既有 `Engine.Exec`）**：
   - 新增可选接口 `StreamingEngine`（`ExecStream(ctx, containerName, workDir, command, env, stdin, onStdout, onStderr)`），由 `PodmanEngine`、`HostEngine` 与 `DispatchEngine` 实现；既有 `Engine.Exec` 直接委托 `ExecStream(..., nil, nil)`，零重复代码且不破坏任何存量 `Engine` Mock。
2. **防切碎滑窗行组装器（`redactingLineStreamer`）**：
   - 分别处理 `stdout` 与 `stderr` 字节流（避免双协程残片交错拼行）；
   - 遇 `\n`（或独立 `\r` 进度条刷新）切出整行，剥离行尾 `\r`，先用本次工具调用的动态 `secrets` 执行 `redactSecrets` 脱敏，再发射回调；
   - 单行无换行累积达到 `16 KiB`（`MaxStreamLineBytes`）时：若 `maxSecretLen > 1`，保留末尾 `holdback = min(maxSecretLen-1, 512)` 字节不发射（先在当前整段缓冲上完成一次 `redactSecrets`，若已命中替换则直接安全切分，否则留住尾部 `holdback` 字节与下一批 `Read` 拼接），从根源上杜绝密钥跨越 `16 KiB` 切块边界泄漏；流结束 `Flush()` 时输出剩余尾部。
3. **会话归属盖章、实时直推前端与 `StallWatchdog` 双重保活**：
   - `session.GateController` 暴露线程安全的 `EmitToolOutput(callID, toolName, text string)`：一方面调用 `g.TouchActivity()` 刷新门禁活跃时间戳，另一方面向 `g.onEvent`（即已由 `stampSessionEvent` 绑定好 `SessionRole`、`Round`、`SessionID`、`Model` 的回调）发射 `harnessruntime.Event{Kind: harnessruntime.EventToolShellOutput, ToolCallID: callID, ToolName: toolName, Text: text}`；
   - 该事件经 `RetryExecutor.runSingleTurnWithWatchdog` 的 `wrappedEvent` 同步刷新 `lastActivity`（双重保障长耗时编译/测试工具运行期间看门狗绝不误杀），并流入 `daemon.nodeLogPipeline.Emit` 二次执行 `Redactor.Scrub` 后实时发布至 PubSub（直推前端 `LogTable`）与 `.jsonl` 归档。

---

## 5. 全量切片拆分总表（`133`–`134`）

严格遵循 `AGENTS.md` §2 反巨石拆分原则，将 Track C 拆分为 **2 个职责单一、可独立回归测试与原子提交的保姆级微切片**：

| 切片编号 | 蓝图文档 | 核心目录 / 文件范围 | 前置依赖 | 核心交付物 |
| :---: | :--- | :--- | :---: | :--- |
| **`133`** | [133-tool-result-ipc-and-security-fencing.md](./133-tool-result-ipc-and-security-fencing.md) | `internal/sandbox/runtime/{spec,podman,host}.go`<br/>`internal/tool/runtime/{ipc*,compiler,executor}.go`<br/>`internal/action/runtime/tool_handler.go`<br/>`internal/worker/{runner,daemon}/...` | 无（与 `122`–`132` 完全正交） | `/.sofa/tool-ipc`（含 `work`/`qc` 物理分卷）挂载、`os.OpenRoot` + `O_NOFOLLOW\|O_NONBLOCK` + `4 MiB` `LimitReader` + `cappedBuffer` 围栏、`(?i)^SOFA_TOOL_` 保留命名空间、`go_tool` 原子写与 `external_tool` Fail-Closed 双模提取、全对抗安全单测与 Podman Tier 2 联调 |
| **`134`** | [134-tool-stdio-live-log-streaming.md](./134-tool-stdio-live-log-streaming.md) | `internal/sandbox/runtime/{spec,podman,host,dispatch}.go`<br/>`internal/tool/runtime/{stream,executor}.go`<br/>`internal/session/{gates,runner}.go`<br/>`internal/worker/runner/worker_runner.go` | `133` | `StreamingEngine.ExecStream`、`redactingLineStreamer`（防跨块切碎密钥滑窗 + `16 KiB` 行上限 + `2 MiB` 洪泛预算）、`GateController.EmitToolOutput` 会话事件盖章、`EventToolShellOutput` 直推 `nodeLogPipeline` 与 `StallWatchdog` 保活验证 |
