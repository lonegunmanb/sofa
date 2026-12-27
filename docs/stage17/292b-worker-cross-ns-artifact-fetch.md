# 分片 292b：Worker 跨 Namespace 只读 Artifact 拉取（分布式预签名透传 + 嵌入式本地验签）

> **上位规范**：执行本分片前必须完整通读 [nib-universal-platform-design.md](./nib-universal-platform-design.md)（§4.3）与前置分片 [292a-namespace-blob-keys-and-grant-api.md](./292a-namespace-blob-keys-and-grant-api.md)。
> **所属阶段**：Stage 17 Track C（命名空间隔离 Blob 与跨命名空间只读 Capability Grant 第 2 片：Worker 侧跨 Namespace 输入流拉取、只读/写隔离封装与 `cmd/nib worker` 接线）
> **前置依赖**：`292a`。
> **工作量预算**：`C=2, B=2 (nib/worker ArtifactStore 双模式边界 + cmd/nib worker 预签名/验签接线), L=3 (实测存量非测试代码: nib/worker/types.go(341) + nib/worker/worker.go(540) + nib/worker/execute.go(853) + cmd/nib/worker_cmd.go(539) = 2,273 LOC；另新建 nib/worker/blob_access.go), S=2 (分布式预签名流式 SHA-256 校验/错误哨兵映射/防令牌日志泄露、嵌入式本地 Grant 验签与空 NS/跨 NS 写阻断), G=0 => SWU=9`（上限 `<=12`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. **在 `nib/worker` 定义零循环依赖的 `BlobPresigner` 边界并实现 `scopedArtifactStore`（`nib/worker/types.go`、`nib/worker/worker.go`、`nib/worker/execute.go` + 新建 `nib/worker/blob_access.go`）**：
     - 在 `nib/worker/types.go` 新增不依赖 `nib/client` 的预签名边界（并在接口注释中冻结错误哨兵契约：实现方须将服务端 `401`/`403` 映射为包装 `blob.ErrAccessDenied`、`400 DIGEST_MISMATCH` 映射为包装 `blob.ErrDigestMismatch`、`404` 映射为包装 `blob.ErrNotFound`，且绝不在错误中回显 `GrantToken`）：
       ```go
       type BlobPresignRequest struct {
           Key        string
           Method     string
           SHA256     string
           SizeBytes  int64
           TTL        time.Duration
           GrantToken string
       }

       type BlobPresigner interface {
           PresignBlob(ctx context.Context, req BlobPresignRequest) (blob.PresignedURL, error)
       }
       ```
       在 `worker.Options` 新增 `BlobPresigner BlobPresigner`、`BlobGrantSigner *blob.GrantSigner`、`BlobHTTPClient *http.Client`、`BlobLegacyReadPrefixes map[string][]string` 与 `EnforceNamespaceBlobKeys bool`；
     - 在 `nib/worker/worker.go` `normalizeWorkerOptions` 中：
       - 复用 `292a` 的单段命名空间校验（`blob.ValidateKey(ns) == nil && !strings.Contains(ns, "/")`）与 `blob.ValidateLegacyCompatPrefix` 对 `opts.BlobLegacyReadPrefixes` 执行启动期校验与防御性深拷贝（非法立即拒绝启动）；
       - 若 `opts.BlobHTTPClient == nil`，初始化并复用一次默认 `5m` 超时 HTTP 客户端（拒绝重定向至非 `http`/`https` 协议，并在跨主机重定向时剥离 `Authorization`、`Cookie` 与预签名自定义头；**绝不原地修改调用方传入的 `opts.BlobHTTPClient`**）；
     - 新建 `nib/worker/blob_access.go` 实现 `scopedArtifactStore`（实现 `executor.ArtifactStore`），并在 `nib/worker/execute.go` `taskRuntime.Artifacts()`（`L661-670`）中返回（当 `r.blobStore != nil || (r.worker != nil && r.worker.opts.BlobPresigner != nil)` 时返回 `scopedArtifactStore`，否则返回 `nil`；`taskCheckpointStore` 保持直用 `r.blobStore` 不破坏存量测试）：
       - **输入 Grant 索引构建**：从 `r.assign.Spec.Inputs` 收集所有 `in.GrantToken != ""` 的项，按 `in.BlobKey` 建索引 `{token, digest}`；若同一 `BlobKey` 出现多条且 `(token, strings.TrimSpace(digest))` 任意字段不一致，立即标记 `ambiguous = true` 并在读取时 fail-closed 返回 `blob.ErrAccessDenied`；
       - **`Get(ctx, key, expectedSHA256)` 严格分流（含空 `ownerNS` 防护与零 nil 指针解引用）**：
         1. 校验 `ctx.Err()`、`blob.ValidateKey(key)` 以及非空 `expectedSHA256` 满足 `blob.IsValidSHA256Hex`（否则返 `blob.ErrDigestMismatch`）；解析 `keyNS, _, isNSKey := blob.ParseNamespaceKey(key)`，取 `ownerNS := strings.TrimSpace(assign.Spec.Owner.Namespace)`；
         2. **空 `ownerNS` Fail-Closed 守卫**：凡 `(isNSKey && ownerNS == "") || (s.enforceNS && ownerNS == "")`，一律直接返回 `blob.ErrAccessDenied`（空 Namespace 任务绝不可读取任何 `ns/<tenant>/...` 键或绕过 `EnforceNamespaceBlobKeys`）；
         3. **跨 Namespace 键（`isNSKey && keyNS != ownerNS`）**：
            - 必须命中 `grant := s.inputGrants[key]` 且 `!grant.ambiguous && grant.token != ""`（否则 fail-closed 返 `blob.ErrAccessDenied`）；
            - 摘要核对：若 `grant.digest != ""` 则须满足 `blob.IsValidSHA256Hex(grant.digest)`（否则返 `blob.ErrDigestMismatch`）；若 `expectedSHA256 != "" && expectedSHA256 != grant.digest` 返 `blob.ErrDigestMismatch`；若 `expectedSHA256 == ""` 绑定 `expectedSHA256 = grant.digest`；
            - **分布式路径（`s.presigner != nil`）**：调用 `s.presigner.PresignBlob(ctx, BlobPresignRequest{Key: key, Method: http.MethodGet, SHA256: expectedSHA256, GrantToken: grant.token})` 获取短时预签名 URL，并通过 `fetchPresignedGet` 流式拉取：
              - 校验 `signed.URL` 为合法 `http`/`https` URL 并附带 `signed.Headers`；所有 `*url.Error` 剥离签名 URL 避免能力令牌泄露；
              - 严格要求 `resp.StatusCode == http.StatusOK`：映射 `404 -> blob.ErrNotFound`、`401/403 -> blob.ErrAccessDenied`、`400` 摘要错（或含 `DIGEST_MISMATCH`）`-> blob.ErrDigestMismatch`，其他非 `200` 在有界排空（`4 KiB`）并关闭 `resp.Body` 后返回脱敏状态码错误；
              - 按优先级 **`X-Nib-Sha256` → `X-Sofa-Sha256` → `X-Amz-Meta-Sofa-Sha256`** 读取响应头摘要（兼容 `nib/server` 本地预签名与 S3 直出）；若响应头摘要非空则校验格式并与 `expectedSHA256` 一致；
              - 返回包装了全流式 `sha256.New()` 的 `verifyingReadCloser`，在 `io.EOF` 严格核验实际流摘要同时匹配 `expectedSHA256`（非空时）与响应头摘要（非空时），并将 EOF 校验结果/错误**缓存在 `ReadCloser` 内**（确保后续重复 `Read` 持续返回 `blob.ErrDigestMismatch` 而不会退化为 `io.EOF`）；
            - **嵌入式路径（`s.presigner == nil && s.store != nil`）**：要求 `s.grantSigner != nil`（为 `nil` 一律 fail-closed 返 `blob.ErrAccessDenied`）；调用 `claims, err := s.grantSigner.Verify(grant.token, key, ownerNS, expectedSHA256)`：将 `blob.ErrInvalidBlobGrant` 与 `blob.ErrExpiredBlobGrant` 以 `fmt.Errorf("%w: %w", blob.ErrAccessDenied, err)` 多重包装（同时满足 `errors.Is(..., blob.ErrAccessDenied)` 与底层原因判断），保持 `blob.ErrAccessDenied` 与 `blob.ErrDigestMismatch` 原样；通过后若 `claims.SHA256 != "" && expectedSHA256 == ""` 绑定 `expectedSHA256 = claims.SHA256`，再直调 `s.store.Get(ctx, key, expectedSHA256)`；
         4. **本 Namespace 键（`isNSKey && keyNS == ownerNS`）**：优先调 `s.store.Get(ctx, key, expectedSHA256)`；若 `s.store == nil && s.presigner != nil` 则申请无 Grant 预签名 `GET` 并走 `fetchPresignedGet`；否则返 `ErrNoBlobStore`；
         5. **非 `ns/` 历史键（`!isNSKey`）**：若 `s.enforceNS`，仅当命中 `blob.MatchesLegacyCompatPrefix(key, s.legacyReadPrefixes[ownerNS])` 时放行，否则返 `blob.ErrAccessDenied`；放行或未开启 `EnforceNamespaceBlobKeys` 时执行与第 4 步相同的存储分发（`s.store != nil` 直调 `s.store.Get`，否则 `s.presigner != nil` 走无 Grant `fetchPresignedGet`，均 nil 返 `ErrNoBlobStore`）；
       - **`Put(ctx, key, r, expectedSHA256)` 严格只写本租户**：
         - **永不采信 `GrantToken` 或 `BlobLegacyReadPrefixes`**；
         - 校验 `ctx.Err()` 与 `blob.ValidateKey(key)`；解析 `keyNS, _, isNSKey := blob.ParseNamespaceKey(key)`；
         - **Fail-Closed 写守卫**：凡 `(isNSKey && (ownerNS == "" || keyNS != ownerNS)) || (!isNSKey && s.enforceNS)` 一律立即返回 `blob.ErrAccessDenied`（空 `ownerNS` 绝不可写入任何 `ns/<tenant>/...` 键或绕过 `EnforceNamespaceBlobKeys`）；
         - `s.store == nil` 返 `ErrNoBlobStore`，否则委托 `s.store.Put(ctx, key, r, expectedSHA256)`。
  2. **`cmd/nib/worker_cmd.go` 预签名/验签启动标志接线及无环分层测试**：
     - 在 `cmd/nib/worker_cmd.go` 新增可选启动标志（在 `prepareWorker` 初始化 `BlobStore` 前校验）：
       - `--server-url`（env: `NIB_SERVER_URL`，非空时校验合法 `http`/`https` URL 与非空 host）与 `--server-token`（env: `NIB_SERVER_TOKEN`）：配置 `--server-url` 时通过 `clientBlobPresigner` 适配器包装 `client.New(serverURL, serverToken)` 注入 `worker.Options.BlobPresigner`，并在适配器内将 `*client.APIError` 翻译为 `worker.BlobPresigner` 哨兵契约（`401`/`403 -> wrap blob.ErrAccessDenied` 且不回显 `GrantToken`、`400 DIGEST_MISMATCH -> wrap blob.ErrDigestMismatch`、`404 -> wrap blob.ErrNotFound`）；
       - `--blob-signing-key`（env: `NIB_BLOB_SIGNING_KEY`）：非空时构造 `blob.NewGrantSigner([]byte(key), nil)` 注入 `worker.Options.BlobGrantSigner`；
       - `--blob-legacy-read-prefix`（`StringArrayVar`，`<ns>=<prefix>`）：先校验 `<ns>` 为合法单段命名空间（`blob.ValidateKey(ns) == nil && !strings.Contains(ns, "/")`）再调 `blob.ValidateLegacyCompatPrefix`，注入 `worker.Options.BlobLegacyReadPrefixes`；
     - **严格无环的分层测试布局（严禁 `nib/worker` 测试反向导入 `nib/server` 或 `nib/client`）**：
       - `nib/worker/blob_access_test.go`（`package worker`，零 `nib/server`/`nib/client` 导入）：白盒覆盖 `scopedArtifactStore` 全 5 支 `Get` 与 `Put`、空 `ownerNS` 阻断、`Inputs` 冲突 Grant `ambiguous` fail-closed、`fetchPresignedGet` 3 种摘要头优先级与 `verifyingReadCloser` 重复 `Read` 持续返回 `ErrDigestMismatch`、跨主机重定向脱敏、`*url.Error` 不泄露签名参数、嵌入式 `blob.NewLocalStore` + `blob.NewGrantSigner`（含 `ErrExpiredBlobGrant`/`ErrInvalidBlobGrant` 多重包装满足 `ErrAccessDenied` 与 `BlobGrantSigner == nil` fail-closed）以及 `s.store == nil` 零 panic；
       - `cmd/nib/worker_cmd_blob_test.go`（`package main`，在包 DAG 上严格位于 `nib/server`、`nib/client`、`nib/worker` 之上，零循环依赖）：覆盖真实 **`nib/server.Server` + `nib/client` (`clientBlobPresigner`) + `nib/worker`** 分布式与嵌入式跨 NS 读取全链路 E2E（含 `403 FORBIDDEN_BLOB_GRANT -> blob.ErrAccessDenied`、`400 DIGEST_MISMATCH -> blob.ErrDigestMismatch` 翻译），以及 `--server-url`/`--blob-signing-key`/`--blob-legacy-read-prefix` 启动校验。
- **严禁触碰的禁区**：
  - 严禁让 `nib/worker`（含其任何 `*_test.go`）导入 `nib/server` 或 `nib/client`；
  - 严禁让 `scopedArtifactStore.Put` 采信 `GrantToken` 或向其他 Namespace 键写入，或允许空 `ownerNS` 绕过 `ns/` 与 `EnforceNamespaceBlobKeys`；
  - 严禁在任何错误信息或日志中输出预签名 URL 查询串（`?cap=...` / S3 签名参数）或原始 `GrantToken`。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Modify | `nib/worker/types.go` | 新增 `BlobPresignRequest`、`BlobPresigner` 接口（含错误哨兵契约）及 `Options` 中 5 个跨 NS Blob 字段 |
| Modify | `nib/worker/worker.go` | `normalizeWorkerOptions` 校验深拷贝 `BlobLegacyReadPrefixes` 并初始化复用默认安全 `BlobHTTPClient` |
| Create | `nib/worker/blob_access.go` | 实现 `scopedArtifactStore`（空 NS/跨 NS 守卫、分布式多头/全流式 `SHA-256` 校验、嵌入式 `GrantSigner.Verify` 哨兵包装与写阻断） |
| Modify | `nib/worker/execute.go` | `L661-670` `taskRuntime.Artifacts()` 返回 `scopedArtifactStore`（兼容 `blobStore == nil && BlobPresigner != nil`） |
| Modify | `cmd/nib/worker_cmd.go` | 新增 `--server-url`/`--server-token`（含哨兵翻译的 `clientBlobPresigner`）、`--blob-signing-key` 与 `--blob-legacy-read-prefix` 校验接线 |
| Create | `nib/worker/blob_access_test.go` | `package worker` 白盒覆盖全部 `Get`/`Put` 分支、空 NS 守卫、冲突 Grant、流式摘要/EOF 缓存与嵌入式 `LocalStore+GrantSigner` |
| Create | `cmd/nib/worker_cmd_blob_test.go` | `package main` 覆盖真实 `nib/server` + `nib/client` + `nib/worker` 分布式/嵌入式跨 NS E2E 与 Worker CLI 标志校验 |

---

## 3. 实施要点与验收门禁

1. **零循环依赖与零凭据安全铁律**：所有新增/修改生产函数严格满足 `funlen <= 80`、`gocognit <= 30`；`nib/worker`（含测试）绝不导入 `nib/server`/`nib/client`；分布式与嵌入式两条路径对无效/过期/越权 Grant 均须满足 `errors.Is(err, blob.ErrAccessDenied)`；空 `ownerNS` 绝不可读取或写入 `ns/<tenant>/...` 键；`*url.Error` 与适配器错误绝不回显预签名 URL 或 `GrantToken`。
2. **验收命令**：
   - `go test -race ./nib/blob/... ./nib/worker/... ./nib/server/... ./cmd/nib/...`
   - `go run ./cmd/nibboundary ./nib/...`
   - `go run ./scripts/check-go-quality.go`
