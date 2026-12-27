# 分片 286a：`executor.proto` 7 个 Sandbox RPC、强类型 `SandboxManager` SPI 与 `process/runtime` 反向处理器

> **上位规范**：执行本分片前必须完整通读 [nib-universal-platform-design.md](./nib-universal-platform-design.md)（§3.1–§3.3）与前置分片 [285e-purge-register-session-and-worker-sidecar.md](./285e-purge-register-session-and-worker-sidecar.md)。
> **所属阶段**：Stage 17 Track B（宿主托管通用 Sandbox 能力第 1 片：Contract-First Proto + Go SPI + gRPC 反向框架，零触碰 `nib/sandbox/runtime` 与 `nib/worker` 宿主状态机）
> **前置依赖**：`285e`。
> **工作量预算**：`C=2, B=2 (executor.proto gRPC 边界 + nib/worker/executor SPI), L=1 (executor.proto(320) + grpccontrol/control.go(251) + executor/spi.go(199) + executor/sandbox_types.go 新增 + process/runtime.go(445) ≈ 1,215 LOC), S=2, G=2 (protoc 代码生成与跨进程 gRPC 流式回归) => SWU=9`（上限 `<=12`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. **在 `nib/proto/nib/executor/v1/executor.proto` 冻结 7 个宿主托管 Sandbox RPC、完整消息与字段号并生成 Go pb**：
     - 扩展 `SandboxCapability`（`L167-170`）及 `service RuntimeService`：
       ```protobuf
       message SandboxCapability {
         bool available = 1;
         string endpoint = 2;
         string scratch_dir = 3;
         repeated string supported_runtimes = 4;
         bool docker_nesting_allowed = 5;
         repeated string named_host_mounts = 6;
       }

       message SandboxResources {
         int64 milli_cpu = 1;
         uint64 memory_bytes = 2;
         repeated string devices = 3;
       }

       message CreateSandboxRequest {
         string runtime = 1;          // "podman"|"docker"|"nerdctl"|"katacontainer"|"host"
         string driver = 2;           // 可选（如 katacontainer 的 "nerdctl"|"docker"）
         string network = 3;          // "none"（默认）| "bridge"
         bool docker_nesting = 4;     // 须命中宿主 WorkerSandboxPolicy 白名单
         SandboxResources resources = 5;
         map<string, string> labels = 6;
       }

       message CreateSandboxResponse {
         string sandbox_id = 1;
         string network_name = 2;
         string docker_host = 3;
         string docker_tls_cert_subpath = 4; // 相对于 scratch_dir 的只读客户端证书子路径
       }

       message ContainerMount {
         string host_subpath = 1;     // 与 named_mount 二选一互斥（相对 scratch_dir）
         string named_mount = 2;      // 与 host_subpath 二选一互斥（宿主白名单只读命名挂载）
         string container_path = 3;   // 容器内合法 POSIX 绝对路径
         bool read_only = 4;
       }

       message CreateContainerRequest {
         string sandbox_id = 1;
         string role_name = 2;
         string image = 3;
         repeated string command = 4;
         repeated string args = 5;
         string working_dir = 6;
         map<string, string> env = 7;
         repeated ContainerMount mounts = 8;
         repeated uint32 expose_ports = 9;
         bool use_llm_proxy = 10;
       }

       message CreateContainerResponse {
         string container_id = 1;
         string container_name = 2;
       }

       message StartContainerRequest {
         string container_id = 1;
       }

       message StartContainerResponse {
         string container_id = 1;
         map<uint32, uint32> forwarded_ports = 2; // container_port -> loopback host_port
         string container_ip = 3;
       }

       message ExecStreamRequest {
         string container_id = 1;
         string working_dir = 2;
         repeated string command = 3;
         map<string, string> env = 4;
         bytes stdin = 5;
         int32 timeout_seconds = 6;
       }

       message ExecStreamChunk {
         string stream = 1;        // "stdout" | "stderr"
         bytes data = 2;
         bool terminal = 3;
         int32 exit_code = 4;
         string error_message = 5; // 对应 grpccontrol freeTextFields 字段 5
       }

       message ForwardEndpointRequest {
         string sandbox_id = 1;
         string container_id = 2;       // 与 scratch_uds_subpath 二选一互斥
         uint32 container_port = 3;     // container_id 非空时须为正整数且已暴露
         string scratch_uds_subpath = 4; // 与 container_id 二选一互斥（相对 scratch_dir）
       }

       message ForwardEndpointResponse {
         string host_endpoint = 1;
         string container_endpoint = 2;
       }

       message RemoveContainerRequest {
         string container_id = 1;
       }

       message RemoveContainerResponse {
         bool removed = 1;
       }

       message DestroySandboxRequest {
         string sandbox_id = 1;
       }

       message DestroySandboxResponse {
         bool destroyed = 1;
       }
       ```
     - 在 `service RuntimeService` 新增上述 7 个 RPC：`CreateSandbox`、`CreateContainer`、`StartContainer`、`ExecStream`（server-streaming）、`ForwardEndpoint`、`RemoveContainer`、`DestroySandbox`；运行 `protoc` 重新生成 `nib/pkg/nibexecutor/v1/{executor.pb.go, executor_grpc.pb.go}`；
     - 在 `nib/worker/executor/grpccontrol/control.go` 的 `freeTextFields` 新增 **`"nib.executor.v1.ExecStreamChunk": {5: true}`**，并在 `nib/worker/executor/grpccontrol/control_test.go` 补充 `ExecStreamChunk.ErrorMessage` 非法 UTF-8 自动修复及 `ExecStreamRequest` 控制字段非法 UTF-8 拒绝单测。
  2. **实体化 `nib/worker/executor` 的强类型 `SandboxManager` Go SPI 与 DTO**：
     - 新建 `nib/worker/executor/sandbox_types.go`，定义与上述 7 组 protobuf 消息 1:1 对应的 Go DTO（`SandboxCapabilities{Endpoint, ScratchDir, SupportedRuntimes, DockerNestingAllowed, NamedHostMounts}`、`SandboxResources`、`SandboxCreateRequest`、`SandboxHandle`、`ContainerMount`、`ContainerCreateRequest`、`ContainerHandle`、`ContainerStartResult`、`ExecStreamRequest`、`ExecStreamChunk`、`ExecStreamResult`、`ForwardEndpointRequest`、`ForwardEndpointResult`）及 3 个哨兵错误（`ErrSandboxPermissionDenied`、`ErrSandboxInvalidArgument`、`ErrSandboxNotFound`）；
     - 在 `nib/worker/executor/spi.go`（`L71`）将空接口 `type SandboxManager interface{}` 替换为强类型接口：
       ```go
       type SandboxManager interface {
           Capabilities() SandboxCapabilities
           CreateSandbox(ctx context.Context, req SandboxCreateRequest) (SandboxHandle, error)
           CreateContainer(ctx context.Context, req ContainerCreateRequest) (ContainerHandle, error)
           StartContainer(ctx context.Context, containerID string) (ContainerStartResult, error)
           ExecStream(ctx context.Context, req ExecStreamRequest, onChunk func(ExecStreamChunk) error) (ExecStreamResult, error)
           ForwardEndpoint(ctx context.Context, req ForwardEndpointRequest) (ForwardEndpointResult, error)
           RemoveContainer(ctx context.Context, containerID string) (bool, error)
           DestroySandbox(ctx context.Context, sandboxID string) (bool, error)
       }
       ```
  3. **实现 `nib/worker/executor/process/runtime.go` 7 个 gRPC 反向处理器与 `-race` 流式并发安全**：
     - 在 `runtimeHandler.capabilities()` 调用 `sandbox.Capabilities()` 填充 `SandboxCapability.{Available: true, Endpoint (优先 caps.Endpoint 否则回落 capabilityEndpoint), ScratchDir, SupportedRuntimes, DockerNestingAllowed, NamedHostMounts}`；
     - 实现全部 7 个 RPC，统一通过 `mapSandboxError(err)` 映射哨兵错误：`ErrSandboxPermissionDenied` → `codes.PermissionDenied`、`ErrSandboxInvalidArgument` → `codes.InvalidArgument`、`ErrSandboxNotFound` → `codes.NotFound`、`context.Canceled`/`DeadlineExceeded` → 对应 gRPC 状态码、`h.rt == nil || h.rt.Sandboxes() == nil` → `codes.Unavailable`；
     - **`ExecStream` 并发发送互斥铁律**：在 `runtimeHandler.ExecStream` 中持有独立 `var sendMu sync.Mutex` 串行化所有 `stream.Send(...)` 调用（防御底层 stdout/stderr 双 goroutine 并发回调引发 gRPC `-race` 竞态）；回调中遇 `stream.Send` 错误立即返回中断执行；正常结束时以 `sendMu` 发出终帧 `ExecStreamChunk{Terminal: true, ExitCode: res.ExitCode, ErrorMessage: strings.ToValidUTF8(res.ErrorMessage, "\uFFFD")}`；
     - 更新 `nib/worker/executor/process/runtime_test.go`（`L25-29`, `L247`）的 `fakeSandboxCapability` 实现实体化 `SandboxManager`（保持 `L268` `GetEndpoint()` 断言绿），并新建 `nib/worker/executor/process/runtime_sandbox_test.go` 验证全部 7 个 RPC 的正常往返、错误码映射、并发 stdout/stderr `ExecStream` 在 `-race` 下零竞态及 `SandboxManager == nil` 返回 `codes.Unavailable`。
- **严禁触碰的禁区**：
  - 严禁在本片修改 `nib/sandbox/runtime`、`nib/worker/{types,worker,execute,emergency_stop}.go` 或 `cmd/nib/worker_cmd.go`（由紧邻分片 `286b` 与 `286c` 完成）；
  - 严禁触碰 `pkg/nibexecutor/v1/aliases.go` 或 `cmd/sofa-executor`（全仓其余 `Sandboxes()` 实现均返回 `nil` 或接口类型，天然零破坏编译）；
  - 严禁 `nib/...` 导入 `internal/...`。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Modify | `nib/proto/nib/executor/v1/executor.proto` | 扩展 `SandboxCapability` 字段 `3..6` 并冻结 7 个 `RuntimeService` Sandbox RPC 与完整消息字段号 |
| Modify | `nib/pkg/nibexecutor/v1/executor.pb.go` | 由 `protoc` 重新生成（严禁手改） |
| Modify | `nib/pkg/nibexecutor/v1/executor_grpc.pb.go` | 由 `protoc` 重新生成（严禁手改） |
| Modify | `nib/worker/executor/grpccontrol/control.go` | `freeTextFields` 新增 `"nib.executor.v1.ExecStreamChunk": {5: true}` |
| Modify | `nib/worker/executor/grpccontrol/control_test.go` | 新增 `ExecStreamChunk.ErrorMessage` UTF-8 修复与 `ExecStreamRequest` 控制字段拒绝单测 |
| Create | `nib/worker/executor/sandbox_types.go` | 冻结 `SandboxCapabilities`、7 组请求/响应 Go DTO 与 3 个哨兵错误 |
| Modify | `nib/worker/executor/spi.go` | `L71` 将 `SandboxManager` 实体化为 8 方法强类型接口 |
| Modify | `nib/worker/executor/process/runtime.go` | `capabilities()` 填充 `SandboxCapability` 并实现 7 个 Sandbox gRPC 处理器与 `sendMu` 串行化 `ExecStream` |
| Modify | `nib/worker/executor/process/runtime_test.go` | `L25-29`/`L247` 更新 `fakeSandboxCapability` 实现实体化 `SandboxManager` |
| Create | `nib/worker/executor/process/runtime_sandbox_test.go` | 覆盖 7 个 Sandbox RPC 往返、错误码映射、`nil` 降级与 `-race` 并发 stdout/stderr `ExecStream` |

---

## 3. 实施要点与验收门禁

1. **Contract-First 与流式并发安全不变量**：所有新增/修改生产函数严格满足 `funlen <= 80`、`gocognit <= 30`；`ExecStream` 必须使用 `sendMu` 保护每一次 `stream.Send`；`ExecStreamChunk.error_message` 字段号必须固定为 `5` 与 `grpccontrol/control.go` 严格一致；全仓其余实现 `Runtime.Sandboxes()` 的调用方必须零改动直接编译通过。
2. **验收命令**：
   - `go test -race ./nib/worker/executor/... ./nib/worker/... ./pkg/nibexecutor/... ./cmd/sofa-executor/... ./internal/worker/runner/...`
   - `go run ./cmd/nibboundary ./nib/...`
   - `go run ./scripts/check-go-quality.go`
