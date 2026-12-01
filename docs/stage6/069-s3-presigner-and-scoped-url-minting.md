# 分片 069：控制面 S3 预签名签发器与 `NodeActor.MintScopedBlobURL` 受限续签接口

## 1. 目标与边界

1. 在 `internal/blob` 定义可选的 `Presigner` 接口与 `PresignedURL` 结构，并在 `internal/blob/s3` 基于仓库已有的 `aws-sdk-go-v2/service/s3`（`s3.NewPresignClient`）实现短效 `GET`、`HEAD` 与绑定 `x-amz-meta-sofa-sha256` 校验头的 `PUT` 预签名生成。
2. 在控制面 `NodeActor`（同步暴露于 `ClientStub` 与 `RemoteNodeControlPlane`）新增受严格 `Epoch` 围栏与对象键白名单保护的 `MintScopedBlobURL` 接口，供运行期节点按需续签日志/检查点快照/产物上传与下载链接。
3. 当 `sofa server` 底层 `BlobStore` 实现 `blob.Presigner`（即 S3 模式）时，`NodeActor`、`MergeActor`（以及 Stage 5 `action` 派发方）在下发任务请求时自动预签当前任务的只读 `PresignedGetURLs`（涵盖 `PlanBlobKey`、声明的 `Imports` 产物与历史检查点暂存快照），使无状态合并与动作任务零回调即可拉取所需对象。

**前置依赖**：Stage 5（`055`；可与 `056`–`068` 并行演进）。

---

## 2. 涉及包与文件清单

- `internal/blob/presign.go`（新增）
- `internal/blob/s3/{presign.go,presign_test.go}`（新增）
- `internal/actor/node/{types.go,actor.go,control_plane_client.go,node_test.go}`
- `internal/actor/merge/{types.go,actor.go,merge_test.go}`
- `internal/worker/daemon/daemon.go`（仅在请求结构体上新增 `PresignedGetURLs` 字段）
- `internal/cli/server_cmd.go`（当 `blobStore` 实现 `blob.Presigner` 时注入各控制面 Actor）

---

## 3. 实现细则与防坑约束

1. **S3 SigV4 元数据头强绑定（关键防坑）**：
   - 现有 `internal/blob/s3/store.go` 在 `Get` / `Stat` 时强制校验对象上的 `x-amz-meta-sofa-sha256` 元数据（缺失或非法会直接报 `blob: digest mismatch`）；
   - 因此 `s3.Store.PresignPut(ctx, key, sha256Hex, sizeBytes, ttl)` **必须**先校验 `blob.ValidateKey(key)` 与 `blob.IsValidSHA256Hex(sha256Hex)`（且 `sizeBytes >= 0`），再向 `PresignPutObject` 传入：
     - `Bucket: aws.String(s.bucket)`、`Key: aws.String(s.s3Key(key))`（自动拼接 `KeyPrefix`）；
     - `ContentLength: aws.Int64(sizeBytes)`；
     - `Metadata: map[string]string{"sofa-sha256": sha256Hex}`；
   - 返回的 `blob.PresignedURL` 同时携带签名 URL、过期时间 `ExpiresAt`（默认 TTL `15m`）以及客户端必须原样附带的请求头（如 `X-Amz-Meta-Sofa-Sha256: <sha256Hex>`），确保 S3 写入后 `sofa server` 原生 `s3.Store.Get` / `Stat` 100% 兼容读取。
2. **`NodeActor.MintScopedBlobURL` 零信任边界校验**：
   - **Epoch 围栏**：若 `req.Epoch == 0 || req.Epoch != state.Epoch` 或节点已离开活跃运行态，立即返回 `StaleEpoch: true, ErrorCode: "STALE_EPOCH"`（客户端映射为 `checkpoint.ErrStaleEpoch`），彻底阻止僵尸旧轮次覆写日志或伪造产物；
   - **对象键严格白名单（先过 `blob.ValidateKey` 防路径穿越）**：
     - `PUT` **仅允许**以下三类键（且必须提供合法 `SHA256` 与 `SizeBytes`）：
       1. 当前节点当前轮次日志键：`daemon.NodeLogBlobKey(runID, nodeAddr, req.Epoch)`（即 `runs/<run>/logs/<node_key>/e<epoch>.jsonl`）；
       2. 当前 Run 产物键：`runs/<sanitized_run_id>/artifacts/<art_id>.zip`；
       3. 当前节点当前轮次检查点暂存快照：`runs/<sanitized_run_id>/checkpoints/<node_key>/seq-<6位数字>-e<epoch>-artifacts.zip`；
     - `GET` / `HEAD` **仅允许**以下三类键：
       1. 当前任务的 `PlanBlobKey`（`runs/<run>/plan/plan.sofaplan`）；
       2. 当前节点声明的 `Imports` 中的上游 `Artifact.BlobKey`；
       3. 当前 `(runID, nodeAddr)` 自己的历史检查点快照（`runs/<sanitized_run_id>/checkpoints/<node_key>/...`，供跨轮次恢复 `RestoreStagingDir` 读取）；
     - 任何跨 `run_id`、跨节点的检查点键、或试图对 `plan.sofaplan` 申请 `PUT` 的请求，一律拒绝并返回 `ErrorCode: "BLOB_INVALID_KEY"`（映射为 `blob.ErrInvalidKey`）。

---

## 4. 必测 TDD Red → Green 用例清单

- **`internal/blob/s3/presign_test.go`**：
  - 验证 `PresignGet`、`PresignHead` 与 `PresignPut` 生成含 `KeyPrefix` 的合法 SigV4 URL，`PresignPut` 将 `x-amz-meta-sofa-sha256` 纳入 `X-Amz-SignedHeaders` 并拒绝非法 SHA-256 或非法对象键。
- **`internal/actor/node/node_test.go` & `internal/actor/merge/merge_test.go`**：
  - 下发 `StartNodeRequest` / `RunMergeCandidateRequest` 时自动填充 `PlanBlobKey` 与 `Imports` 的 `PresignedGetURLs`（本地 `LocalStore` 下保持为空且不报错）；
  - `MintScopedBlobURL` 放行合法本轮日志/产物/检查点键，精准拦截过期 `epoch`（返回 `ErrStaleEpoch`）、其他 `run_id` 键、其他节点日志键及篡改 `plan.sofaplan` 的 `PUT` 请求（返回 `ErrInvalidKey`）。
