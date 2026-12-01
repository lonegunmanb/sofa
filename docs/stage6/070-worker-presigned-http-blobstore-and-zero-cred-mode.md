# 分片 070：算力面 `PresignedHTTPBlobStore` 与 `sofa worker` 零全局凭证启动模式

## 1. 目标与边界

1. 新建 `internal/blob/presigned`，基于标准库 `net/http` 实现满足 `blob.Store` 接口的 `PresignedHTTPBlobStore`（仅发送标准 HTTPS `GET`/`HEAD`/`PUT` 请求并强校验流式 SHA-256，显式禁止 `Delete` 与 `DeletePrefix`）。
2. 升级 `WorkerDaemon` 支持 `Options.BlobStore == nil` 的**零全局凭证模式**：每次收到 `StartNodeRequest`、`RunMergeCandidateRequest`（及 Stage 5 的 `ExecuteActionRequest`）时，动态构建仅对该次任务有效的受限 `PresignedHTTPBlobStore` 实例注入 `.sofaplan` 解包、`nodeLogPipeline` 与 `artifact.Service`（若算力机显式配置了本地 `--blob-dir` 或内网 `--s3-bucket` 则保持向后兼容）。
3. 放宽 `internal/cli/worker_cmd.go` 启动校验：允许独立 `sofa worker` 在**不传 `--s3-bucket` 且不传 `--blob-dir`** 的情况下零凭证启动（修复 `--state-dir` 隐式拼出本地空 `blobs/` 目录的隐患）。

**前置依赖**：`069`。

---

## 2. 涉及包与文件清单

- `internal/blob/presigned/{store.go,store_test.go}`（新增）
- `internal/worker/daemon/{daemon.go,daemon_test.go}`
- `internal/cli/{worker_cmd.go,worker_cmd_test.go}`
- `docs/architecture-contract.md`

---

## 3. 实现细则与防坑约束

1. **`PresignedHTTPBlobStore` 读写校验与自动续签契约**：
   - 初始化参数：接收下发期预签的 `initialGet map[string]blob.PresignedURL`、可选的按需签发回调 `URLMinter`（节点任务绑定至 `RemoteNodeControlPlane.MintScopedBlobURL`；合并任务仅需只读 `initialGet` 即可设置 `URLMinter = nil`）及可选 `*http.Client`；
   - **`Put(ctx, key, r, expectedSHA256)`**：
     1. 校验 `blob.ValidateKey(key)` 与可选 `expectedSHA256` 格式；
     2. 将输入流写入受限权限（`0600`）临时文件并同步计算 `actualSHA256` 与 `sizeBytes`——若 `expectedSHA256 != ""` 且不匹配，**在发起任何网络请求前**立即返回 `blob.ErrDigestMismatch`；
     3. 调用 `URLMinter` 申请绑定 `(Method: PUT, Key: key, SHA256: actualSHA256, SizeBytes: sizeBytes)` 的短效预签名 URL，携带 `Content-Length: sizeBytes` 与签发器返回的全部签名头（含 `X-Amz-Meta-Sofa-Sha256`）发起 `HTTP PUT`，非 `2xx` 状态码返回带响应摘要的明确错误；
   - **`Get(ctx, key, expectedSHA256)` & `Stat(ctx, key)`**：
     1. 优先复用 `initialGet[key]` 中尚未过期（预留 `30s` 提前量）的预签名链接；若缓存缺失、即将过期或首次请求遇到过期 `403` 且配置了 `URLMinter`，自动调用 `URLMinter` 刷新短效 `GET`/`HEAD` 链接并重试一次；
     2. `HTTP 404` 统一映射为 `blob.ErrNotFound`；响应头中的 `X-Amz-Meta-Sofa-Sha256` 与流式读取到 `io.EOF` 时的实际 SHA-256 / `Content-Length` 执行与 `internal/blob/s3` 完全一致的防篡改校验，不匹配一律返回 `blob.ErrDigestMismatch`；
   - **彻底剥夺枚举与删除权限**：`Delete` 与 `DeletePrefix` 直接返回 `ErrUnsupportedOperation`（算力机永远无法枚举桶或删除任何对象）。
2. **`.sofaplan` 本地缓存与 `--state-dir` 防坑约束**：
   - `WorkerDaemon.ensureRunBundleExtracted` 改为接收本次任务解析出的 `taskBlobStore blob.Store`（使多个并发节点仍可通过 `singleflight` 安全共享已验签的本地只读 `.sofaplan` 解包目录，而首次下载走当前任务的预签名 `GET` URL）；
   - **关键 CLI 防坑**：在 `internal/cli/worker_cmd.go` 中，仅当用户显式传入 `--s3-bucket` 或 `--blob-dir` 时才调用 `openBlobStore` 构造全局 `blobStore`；当两者均未传入时（**即使传入了 `--state-dir` 用于存放 `tool-cache` 与 `worker-tmp`**），**严禁**再隐式把 `defaultBlobDir` 设为 `<state-dir>/blobs`，而是令全局 `blobStore = nil` 进入零凭证预签名模式（`sofa server --dev` 则继续保留默认 `<state-dir>/blobs` 不变）。

---

## 4. 必测 TDD Red → Green 用例清单

- **`internal/blob/presigned/store_test.go`（本地 `httptest.Server` 模拟 S3 SigV4 头校验与过期）**：
  - 验证 `Put` 准确携带 `Content-Length` 与 `X-Amz-Meta-Sofa-Sha256`、摘要不匹配零网络提前拦截；
  - 验证 `Get` 命中预签缓存、临期/`403` 自动经 `URLMinter` 续签、`404` 映射 `blob.ErrNotFound`、流式字节篡改在 `EOF` 返回 `blob.ErrDigestMismatch`，以及 `Delete`/`DeletePrefix` 被拒绝。
- **`internal/worker/daemon/daemon_test.go` & `internal/cli/worker_cmd_test.go`**：
  - `WorkerDaemon` 在 `BlobStore: nil` 下接收携带 `PresignedGetURLs` 的 `StartNodeRequest` 与 `RunMergeCandidateRequest`，完整跑通 `.sofaplan` 拉取、上游 `Imports` 解包、产物上传与 `e1.jsonl` 日志归档；
  - `sofa worker --state-dir <dir>`（不传 `--blob-dir` 与 `--s3-bucket`）成功以零全局凭证模式启动，不会误创建本地孤岛 `blobs/` 目录。
