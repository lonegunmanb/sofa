# 分片 287：官方内置 `sandbox.container` 执行器（`nib/worker/executor/container`）

> **上位规范**：执行本分片前必须完整通读 [nib-universal-platform-design.md](./nib-universal-platform-design.md)（§3.4、§4.3、§5.2）与前置分片 [286a-sandbox-manager-spi-and-runtime-rpcs.md](./286a-sandbox-manager-spi-and-runtime-rpcs.md)、[286c-worker-sandbox-policy-and-scratch-jail.md](./286c-worker-sandbox-policy-and-scratch-jail.md)、[286d-task-sandbox-manager-and-worker-wiring.md](./286d-task-sandbox-manager-and-worker-wiring.md)。
> **所属阶段**：Stage 17 Track B（官方开箱即用容器执行器，服务 `nerv` 采集器、通用 `Job` 与 `Deployment` 副本）
> **前置依赖**：`286a`、`286c`、`286d`。
> **工作量预算**：`C=3, B=2 (消费 SandboxManager/ArtifactStore/EventSink SPI + cmd/nib 注册), L=1 (新增 nib/worker/executor/container/{payload.go, executor.go, artifacts.go, probe.go} ≈ 600 LOC + cmd/nib/worker_cmd.go 3 行注册), S=3 (输入/输出防逃逸与流校验、探针同步/截断状态机、oneshot/service 结算与部分回滚), G=0 => SWU=9`（上限 `<=12`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. **定义并严格校验 `ContainerTaskPayload` 与 `ReadinessProbe`（`nib/worker/executor/container/payload.go`）**：
     - 导出执行器名 `const ExecutorName = "sandbox.container"` 及载荷结构体（与上位设计 §3.4 1:1 对齐，采用 `DisallowUnknownFields` + 尾随多 JSON token 拒绝的严格解码）：
       ```go
       type OutputArtifact struct {
           Name    string `json:"name"`
           RelPath string `json:"rel_path"` // 相对于容器 /outputs（对应 scratch_dir/outputs/）
       }

       type ReadinessProbe struct {
           Command          []string `json:"command"`                     // 非空且首项非纯空白，容器内 exec 探针
           IntervalSeconds  int      `json:"interval_seconds,omitempty"`  // 0->默认 5；范围 [1, 300]；负数拒绝
           TimeoutSeconds   int      `json:"timeout_seconds,omitempty"`   // 0->默认 3；范围 [1, 60]；负数拒绝
           SuccessThreshold int      `json:"success_threshold,omitempty"` // 0->默认 1；范围 [1, 10]；负数拒绝
           FailureThreshold int      `json:"failure_threshold,omitempty"` // 0->默认 3；范围 [1, 10]；负数拒绝
       }

       type ContainerTaskPayload struct {
           Runtime        string            `json:"runtime,omitempty"` // 白名单 {"", "podman", "docker", "nerdctl", "katacontainer"}；空按此优先级从 SupportedRuntimes 择一
           Driver         string            `json:"driver,omitempty"`
           Image          string            `json:"image"`             // 非空，拒绝空白与控制字符
           Command        []string          `json:"command"`           // 非空且 strings.TrimSpace(Command[0]) != ""
           Args           []string          `json:"args,omitempty"`
           WorkingDir     string            `json:"working_dir,omitempty"` // 空或干净 POSIX 绝对路径（拒绝 \、NUL/\r/\n、..）
           Env            map[string]string `json:"env,omitempty"`         // key 非空且拒绝 =、NUL/\r/\n；value 拒绝 NUL
           Network        string            `json:"network,omitempty"`     // ""|"none"（默认）|"bridge"
           Mode           string            `json:"mode,omitempty"`        // ""|"oneshot"（默认）|"service"
           ExposePorts    []uint32          `json:"expose_ports,omitempty"` // 每项须在 [1, 65535]
           ReadinessProbe *ReadinessProbe   `json:"readiness_probe,omitempty"`
           OutputPaths    []OutputArtifact  `json:"output_paths,omitempty"` // 最多 64 项，Name/RelPath 非空、无重名且无重复路径
           GraceSeconds   int               `json:"grace_seconds,omitempty"` // 0->默认 15；范围 [1, 300]；负数拒绝
       }
       ```
     - 硬边界校验常量：`MaxOutputFiles = 64`、`MaxOutputFileBytes = 128 << 20`（`128 MiB`）、`MaxOutputTotalBytes = 512 << 20`（`512 MiB`）、`MaxInputTotalBytes = 512 << 20`（`512 MiB`）、`MaxProbeOutputBytes = 4 << 10`（`4 KiB`）；
     - 显式拒绝 `"host"`、`"kirk"`、`"gvisor"` 等非白名单运行时；当 `Runtime == ""` 且 `sb.Capabilities().SupportedRuntimes` 中无可用容器运行时（为空或仅含 `"host"`）时直接结算为 `Outcome{Status: model.TaskStatusFailed, ErrorMessage: ...}`；拒绝含 `..`/绝对路径/盘符/反斜杠/NUL 的 `OutputArtifact.RelPath`。
  2. **实现根隔离安全输入落盘与 `ns/<namespace>/...` 对齐的硬上限产物收集（`nib/worker/executor/container/artifacts.go`）**：
     - **统一根安全链**：两个函数入口均先校验 `scratchDir := sb.Capabilities().ScratchDir` 非空，经 `os.Lstat(scratchDir)` 拒绝符号链接/Windows junction/非目录（`Mode()&(os.ModeSymlink|os.ModeIrregular) == 0 && IsDir()`），再打开 `scratchRoot, err := os.OpenRoot(scratchDir)`（`defer scratchRoot.Close()`），绝不直接 `os.OpenRoot(filepath.Join(scratchDir, "inputs"|"outputs"))` 以免跟随子目录自身符号链接；
     - **输入落盘 `stageInputs(ctx, artifacts, scratchRoot, inputs)`**：
       - `len(inputs) == 0` 直接返回；否则要求 `rt.Artifacts() != nil`；
       - 经 `scratchRoot.Lstat("inputs")` 校验非符号链接目录（不存在则 `scratchRoot.Mkdir("inputs", 0o700)`），打开 `inputsRoot, err := scratchRoot.OpenRoot("inputs")`；
       - 每项输入以 `rel := ref.RelPath`（空时回落 `ref.Name`）经同一安全相对路径校验并拒绝重复路径；校验并规范化 `ref.Digest`（空→`""`；非空则剥离可选 `"sha256:"` 前缀并强制 `blob.IsValidSHA256Hex`，拒绝非法摘要）；
       - 逐段在 `inputsRoot` 内 `Lstat` + 创建父目录；调用 `rc, _, err := rt.Artifacts().Get(ctx, ref.BlobKey, expectedHex)`，用 **`io.LimitReader(rc, remaining+1)`** 写入 `inputsRoot` 内临时文件——**若实际写入 `> remaining` 立即报错失败（严禁静默截断）**，必须显式检查 `rc.Close()` 错误（确保 `verifyingReadCloser` EOF SHA-256 校验执行），关闭临时文件后原子 `inputsRoot.Rename(tmpName, rel)`；
     - **输出产物收集 `collectOutputs(ctx, artifacts, task, scratchRoot, outputSpecs)`**：
       - `len(outputSpecs) == 0` 立即返回 `(nil, "", nil)`（无需 `rt.Artifacts() != nil` 或 `outputs/` 存在）；
       - 否则要求 `rt.Artifacts() != nil`，经 `scratchRoot.Lstat("outputs")` 校验非符号链接目录并打开 `outputsRoot, err := scratchRoot.OpenRoot("outputs")`；
       - 逐项经 `outputsRoot.Lstat` 逐段拒绝 `os.ModeSymlink|os.ModeIrregular`，通过 `outputsRoot.Open(relPath)` 打开并校验 `f.Stat()`（`Mode().IsRegular()` 且 `Size() <= MaxOutputFileBytes`）；
       - 流式计算 SHA-256（`io.LimitReader(f, MaxOutputFileBytes+1)` 校验 `actual <= MaxOutputFileBytes` 且 `total + actual <= MaxOutputTotalBytes`），**在上传前显式 `if _, err := f.Seek(0, io.SeekStart); err != nil { return ... }` 回卷文件偏移**，再以规范键 **`ns/<namespace>/<taskSegment>/g<gen>-a<att>/outputs/<relKeyPath>`**（对齐 Track C Slice `292` `ns/<namespace>/...` 写授权前缀：校验 `task.Spec.Owner.Namespace` 为合法单段 `[A-Za-z0-9._-]+`；`task.TaskID` 与 `relPath` 满足 `blob.ValidateKey` 时原样使用否则确定性清洗并附加短哈希且保留原始 `ArtifactRef.RelPath`；上传前断言 `blob.ValidateKey(blobKey) == nil`）调用 `rt.Artifacts().Put(ctx, blobKey, io.LimitReader(f, actual), shaHex)`（裸 64 位小写 hex）；
       - **确定性 `OutcomeDigest`**：将收集到的 `ArtifactRefs` 按 `Name` 升序排列，对 `name + "\x00" + rel_path + "\x00" + digest + "\n"` 拼接流求 SHA-256 并格式化为 `"sha256:" + hex`（兼容 `nib/worker/execute.go:349-388` `isOpaqueDigest`）。
  3. **实现 `oneshot`/`service` 容器执行器、同步化 `ReadinessProbe`、§5.2 阶段/日志事件与 `cmd/nib` 注册（`probe.go`、`executor.go`、`cmd/nib/worker_cmd.go`）**：
     - **`nib/worker/executor/container/probe.go`**：
       - 在本包定义消费者侧可选接口 `type ReadinessReporter interface { ReportReadiness(ctx context.Context, ready bool, message string) error }`（对 `rt` 做类型断言，零改动 `nib/worker/executor/spi.go`，供 Track C Slice `289` 无缝对接）；
       - 实现 `runReadinessProbeLoop(probeCtx, sb, containerID, probe, onChange)`：初始 `currentlyReady = false`；每次探测用 `tickCtx, cancel := context.WithTimeout(probeCtx, time.Duration(probe.TimeoutSeconds)*time.Second)` + `ExecStreamRequest{ContainerID, Command: probe.Command, TimeoutSeconds: probe.TimeoutSeconds}` 调用 `sb.ExecStream`；**`cappedChunkCollector(MaxProbeOutputBytes)` 最多缓冲 `4 KiB`、静默丢弃超出字节并恒返回 `nil`（绝不因探测输出冗长返回错误误杀健康 `ExecStream`）**；`probeCtx.Err() != nil` 时静默退出不发翻转；成功（`err == nil && res.ExitCode == 0`）清零失败计数并累加成功计数，达 `SuccessThreshold` 时仅在 `!currentlyReady` 时翻转 `false -> true`；失败清零成功计数并累加失败计数，达 `FailureThreshold` 时仅在 `currentlyReady` 时翻转 `true -> false`；每次翻转经 `if sink := rt.Events(); sink != nil` 发 `nib.task.readiness`（`{"ready": bool, "message": string}`）并调用可选 `ReadinessReporter`。
     - **`nib/worker/executor/container/executor.go`**：
       - 所有 `rt.Events().Emit(...)` 必须判空 `if sink := rt.Events(); sink != nil`；
       - **严格对齐上位设计 §5.2（Slice `295`）的 `nib.task.stage` 与 `nib.task.log` 线协议**：
         - `nib.task.stage`：`{"stage_id":"prepare"|"pull"|"run"|"collect_outputs","iteration":1,"status":"running"|"succeeded"|"failed","summary":"...","started_at":"<RFC3339UTC>","finished_at":"<RFC3339UTC>"}`（每阶段必发开始 `running` 与结束 `succeeded`/`failed` 成对事件）；
         - `nib.task.log`：`{"stream":"stdout"|"stderr","text":"<ToValidUTF8>","stage_id":"run"}`；
       - **精确 1:1 `SandboxManager` 调用与部分创建回滚**：
         - `CreateSandbox(ctx, SandboxCreateRequest{Runtime: resolvedRuntime, Driver: payload.Driver, Network: effectiveNetwork, DockerNesting: false})`（`Resources` 留空以继承 `286d` 权威 `task.Spec.Resources` 与 `act.allocatedDevices`）；
         - `CreateContainer(ctx, ContainerCreateRequest{SandboxID: sbHandle.SandboxID, RoleName: "main", Image: payload.Image, Command: keepAliveCommand, WorkingDir: payload.WorkingDir, Env: payload.Env, Mounts: mounts, ExposePorts: payload.ExposePorts, UseLLMProxy: false})`（`keepAliveCommand = []string{"/bin/sh", "-c", "trap 'exit 0' TERM INT; while :; do sleep 3600 & wait $!; done"}`，文档明确要求镜像含 `/bin/sh`；`mounts` 恒含 `outputs -> /outputs (ReadOnly: false)`，有输入时附 `inputs -> /inputs (ReadOnly: true)`）；
         - `StartContainer(ctx, ctr.ContainerID)`；
         - 探针生命周期同步：`probeCtx, stopProbe := context.WithCancel(ctx)` + `var probeWG sync.WaitGroup` + 幂等 `stopAndWaitProbe()`，**在 `ExecStream` 返回后（`collect_outputs` 之前）以及脱离 `ctx`（`GraceSeconds` 超时）的 `defer` 清理首步均必须调用 `stopAndWaitProbe()`**（杜绝探针与 `RemoveContainer` 或 `rt.finalizeEvents()` 竞态）；`defer` 清理按已创建的局部资源依次执行：若 `containerID != ""` 调 `RemoveContainer`，无论其是否报错只要 `sandboxID != ""` 均无条件调用 `DestroySandbox`；
         - 主执行：`sb.ExecStream(ctx, ExecStreamRequest{ContainerID: ctr.ContainerID, WorkingDir: payload.WorkingDir, Command: append(append([]string(nil), payload.Command...), payload.Args...)}, emitLogChunk)`；
         - **精确结算**：`ctx.Err() != nil` → 返回 `ctx.Err()`；`execErr != nil` → `Outcome{Status: TaskStatusFailed, ErrorMessage: execErr.Error()}`；`Mode == "oneshot"` 时 `exitCode == 0` 收集 `OutputPaths` 返回 `TaskStatusSucceeded`（产物异常则 `TaskStatusFailed`），非 0 返回 `TaskStatusFailed`；`Mode == "service"` 时任何非取消退出（含 `exitCode == 0`）均返回 `Outcome{Status: TaskStatusFailed, ErrorMessage: ...}`；
     - **内置注册与 CLI 测试（`cmd/nib/worker_cmd.go:386`、`cmd/nib/worker_cmd_test.go`）**：在 `buildWorkerExecutors` 注册 `container.ExecutorName` (`"sandbox.container"`) → `container.New()`，并在 `cmd/nib/worker_cmd_test.go` 补充注册校验单测；
     - 新增 `nib/worker/executor/container/executor_test.go`：覆盖载荷校验白名单、`oneshot` 成功 + 输入/输出 SHA-256 校验（含 `Seek(0)` 与 `ns/<ns>/...` 键校验）+ 成对 §5.2 `nib.task.stage`/`nib.task.log`、`oneshot` 非零失败、`service` exit 0 失败、`ReadinessProbe` 阈值翻转 + `4 KiB` 不中断截断 + `probeWG` 排空、`OutputPaths` 符号链接/`>128 MiB`/`>512 MiB`/`>64` 拒绝、以及取消/部分创建失败逆序清理。
- **严禁触碰的禁区**：
  - 严禁 `nib/worker/executor/container` 导入 `nib/worker` 或 `internal/...`（仅依赖 `nib/worker/executor`、`nib/model`、`nib/blob` 与标准库）；
  - 严禁直接调用 `docker`/`podman` CLI 或绕过 `SandboxManager` SPI；
  - 严禁在本片修改 `TaskActor`、`nib/worker/executor/spi.go` 或 `executor.proto`。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Create | `nib/worker/executor/container/payload.go` | 定义 `ExecutorName`、`ContainerTaskPayload`/`ReadinessProbe`/`OutputArtifact` 与完整硬边界校验 |
| Create | `nib/worker/executor/container/artifacts.go` | 实现根安全 `stageInputs`（SHA-256 + `remaining+1` 防截断）与 `collectOutputs`（`Seek(0)` + `ns/<ns>/...` 键 + `128 MiB`/`512 MiB`/`64` 上限） |
| Create | `nib/worker/executor/container/probe.go` | 实现消费者侧 `ReadinessReporter`、`4 KiB` 非中止截断 `cappedChunkCollector` 与 `runReadinessProbeLoop` 阈值状态机 |
| Create | `nib/worker/executor/container/executor.go` | 实现 `sandbox.container` `TaskExecutor`（§5.2 `nib.task.stage`/`log`、`probeWG` 排空、`oneshot`/`service` 结算与部分清理） |
| Create | `nib/worker/executor/container/executor_test.go` | 覆盖 `oneshot`/`service`、探针阈值与 `4 KiB` 截断、输入/输出安全硬边界与取消/部分失败清理测试 |
| Modify | `cmd/nib/worker_cmd.go` | `L386` `buildWorkerExecutors` 内置注册 `container.ExecutorName` (`"sandbox.container"`) |
| Modify | `cmd/nib/worker_cmd_test.go` | 补充断言 `buildWorkerExecutors` 注册了 `sandbox.container` 执行器 |

---

## 3. 实施要点与验收门禁

1. **包依赖、契约对齐与资源硬边界铁律**：所有新增/修改生产函数严格满足 `funlen <= 80`、`gocognit <= 30`；`nib/worker/executor/container` 绝不导入 `nib/worker` 或 `internal/...`；`nib.task.stage` 必须严格匹配 §5.2 `stage_id`/`iteration`/`status`/`started_at`/`finished_at`；输出键必须带 `ns/<namespace>/...` 前缀且通过 `blob.ValidateKey`；`collectOutputs` 上传前必须 `Seek(0, io.SeekStart)`；`stopAndWaitProbe()` 必须在 `collect_outputs` 与 `RemoveContainer` 之前执行；`cappedChunkCollector` 超 `4 KiB` 静默丢弃并恒返 `nil`；`Mode == "service"` 任意非取消退出均结算为 `FAILED`。
2. **验收命令**：
   - `go test -race ./nib/worker/executor/container/... ./cmd/nib/...`
   - `go run ./cmd/nibboundary ./nib/...`
   - `go run ./scripts/check-go-quality.go`
