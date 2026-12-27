# 分片 292a：命名空间隔离 Blob 键前缀、HMAC-SHA256 只读 Grant 签发与 `POST /api/v1/blobs/grant`

> **上位规范**：执行本分片前必须完整通读 [nib-universal-platform-design.md](./nib-universal-platform-design.md)（§4.3）与前置分片 [291a-multi-principal-auth-and-endpoint-isolation.md](./291a-multi-principal-auth-and-endpoint-isolation.md)。
> **所属阶段**：Stage 17 Track C（命名空间隔离 Blob 与跨命名空间只读 Capability Grant 第 1 片：共享键前缀/Grant 验签原语、`ArtifactRef.GrantToken`、服务端隔离与签发 API 及 `nib/client` SDK）
> **前置依赖**：`291a`。
> **工作量预算**：`C=3, B=2 (nib/blob+server Blob 隔离与 Grant API + nib/client SDK), L=3 (实测存量非测试代码: nib/model/task.go(396) + nib/server/blobs.go(398) + nib/server/server.go(581) + nib/client/types.go(232) + nib/client/client.go(278) + cmd/nib/server_cmd.go(318) = 2,203 LOC；另新建 nib/blob/namespace.go), S=2 (域分离 HMAC-SHA256 防令牌混用、PUT/GET/HEAD 跨租户与旧前缀纵深校验、TTL 截断与 S3 摘要强绑定), G=0 => SWU=10`（上限 `<=12`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. **在 `nib/blob` 沉淀零依赖的命名空间键解析、历史前缀纵深校验与域分离 HMAC-SHA256 只读 Grant 原语（新建 `nib/blob/namespace.go` + 扩展 `nib/model/task.go`）**：
     - 在 `nib/blob/namespace.go`（纯 Go 标准库，供 `nib/server` 与 `292b` 的 `nib/worker` 共用，杜绝反向依赖 `nib/server`）定义：
       - 常量：`NamespaceKeyPrefix = "ns/"`、`BlobGrantModeReadOnly = "ro"`、`DefaultBlobGrantTTL = 24 * time.Hour`、`MaxBlobGrantTTL = 7 * 24 * time.Hour`；
       - 哨兵错误：`ErrInvalidBlobGrant`、`ErrExpiredBlobGrant`、`ErrAccessDenied`；
       - 键解析、构造与历史兼容前缀纵深校验：
         - `ParseNamespaceKey(key string) (namespace, relPath string, ok bool)`：先调用 `ValidateKey(key)` 拒绝 `/`、`.`、`..`、空段与非 `[A-Za-z0-9._-]` 字符；确认前缀为 `"ns/"` 并按首个 `/` 切分出非空 `namespace` 与非空 `relPath`；
         - `NamespaceKey(namespace, relPath string) (string, error)`：校验 `namespace` 为单个合法路径段（`ValidateKey(namespace) == nil && !strings.Contains(namespace, "/")`）并拼接 `"ns/" + namespace + "/" + relPath`，经 `ParseNamespaceKey` 校验后返回；
         - `ValidateLegacyCompatPrefix(prefix string) (string, error)`：拒绝空串、首尾空白、前导 `/`、去除单个尾随 `/` 后不满足 `ValidateKey` 的前缀，以及 **`"ns"` 或任何以 `"ns/"` 开头的前缀**；合法时返回规范化后的 `<trimmed>/`；
         - `MatchesLegacyCompatPrefix(key string, prefixes []string) bool`：**首行立即拒绝 `ValidateKey(key) != nil || strings.HasPrefix(key, NamespaceKeyPrefix)`**（`ns/...` 键永不命中历史兼容前缀）；逐一跳过未通过 `ValidateLegacyCompatPrefix` 的项，仅在命中规范化 `<prefix>/` 时返回 `true`（**仅限历史 `GET`/`HEAD` 过渡读取，绝不放行 `PUT`**）；
       - 域分离只读能力令牌 `GrantClaims` 与 `GrantSigner`：
         ```go
         type GrantClaims struct {
             Key      string `json:"key"`
             SHA256   string `json:"sha256,omitempty"`
             OwnerNS  string `json:"owner_ns"`
             TargetNS string `json:"target_ns"`
             Exp      int64  `json:"exp"`  // UnixNano UTC
             Mode     string `json:"mode"` // 恒为 "ro"
         }
         ```
         - `NewGrantSigner(key []byte, clock func() time.Time) (*GrantSigner, error)`：要求 `len(key) > 0` 并克隆密钥；`clock == nil` 时默认 `func() time.Time { return time.Now().UTC() }`；签名时在 JSON 载荷前拼接域分离前缀 `"nib-blob-grant-v1:"`，HMAC-SHA256 编码为 `<base64url(payload)>.<base64url(sig)>` 并以 `hmac.Equal` 验签，与 `blobs.go` 的 `blobCapability` URL 令牌在密码学上完全隔离；
         - `Mint(claims GrantClaims) (string, error)`：校验 `ParseNamespaceKey(claims.Key)` 返回 `ns == claims.OwnerNS`、`TargetNS` 为合法单段命名空间（`ValidateKey(t) == nil && !strings.Contains(t, "/")`）、`Mode == BlobGrantModeReadOnly`、非空 `SHA256` 满足 `IsValidSHA256Hex`、且 `now < claims.Exp && claims.Exp - now <= int64(MaxBlobGrantTTL)`；
         - **精确 5 步验签顺序**（`VerifyForAllowedNamespaces(token, expectedKey string, allowNS func(string) bool, expectedSHA256 string) (GrantClaims, error)`；`Verify(token, expectedKey, expectedTargetNS, expectedSHA256 string)` 先验 `expectedTargetNS` 为合法单段命名空间后委托 `VerifyForAllowedNamespaces(..., func(ns string) bool { return ns == expectedTargetNS }, ...)`）：
           1. `token` 非空且不含空白、可拆分为两段 `<payload>.<sig>`、`"nib-blob-grant-v1:" || payload` 的 HMAC-SHA256 经 `hmac.Equal` 匹配、JSON 以 `DisallowUnknownFields()` + 尾随 EOF 严格解码 → 否则返 `ErrInvalidBlobGrant`；
           2. 结构性校验：`claims.Mode == BlobGrantModeReadOnly`、`ParseNamespaceKey(claims.Key)` 命中且 `ns == claims.OwnerNS`、`claims.TargetNS` 为合法单段命名空间、`claims.Exp > 0`、非空 `claims.SHA256` 满足 `IsValidSHA256Hex` → 否则返 `ErrInvalidBlobGrant`；
           3. 过期校验：`now > claims.Exp` → 返 `ErrExpiredBlobGrant`；
           4. 键与目标租户绑定：`claims.Key != expectedKey` → 返 `ErrInvalidBlobGrant`；`allowNS == nil || !allowNS(claims.TargetNS)` → 返 **`ErrAccessDenied`**；
           5. 摘要绑定：`(expectedSHA256 != "" && !IsValidSHA256Hex(expectedSHA256)) || (claims.SHA256 != "" && expectedSHA256 != "" && claims.SHA256 != expectedSHA256)` → 返 `ErrDigestMismatch`；
     - 在 `nib/model/task.go`（`L237-262`）为 `ArtifactRef` 新增 `GrantToken string \`json:"grant_token,omitempty"\``；在 `ArtifactRef.Validate()` 中校验非空 `GrantToken` 长度 `<= 4096` 字节且每个字节严格属于可打印 ASCII `0x21..0x7e`（拒绝所有 `b <= ' ' || b >= 0x7f`，杜绝空白、控制字符及非 ASCII 空白）。
  2. **服务端命名空间 Blob 隔离与 `POST /api/v1/blobs/grant` 端点（`nib/server/blobs.go`、`nib/server/server.go`、`cmd/nib/server_cmd.go`）**：
     - **`nib/server/server.go`**：
       - `Config` 新增 `BlobLegacyReadPrefixes map[string][]string`（按调用方 Namespace 隔离的历史读白名单，默认空）；`server.New` 启动期强制校验并防御性深拷贝/规范化该映射：每个 map key 必须是合法单段命名空间（`blob.ValidateKey(ns) == nil && !strings.Contains(ns, "/")`，拒绝 `"*"`/`"."`/`".."`/空白），每个前缀必须通过 `blob.ValidateLegacyCompatPrefix`，任一非法即快速失败；
       - `server.New` 复用 `newBlobCapabilitySigner` 已解析出的 `signer.key` 构造 `blob.NewGrantSigner(signer.key, cfg.Clock)`（兼容多主体模式下 `BlobSigningKey` 与 `APIToken` 均为空时自动生成的 32 字节密钥，且因 `"nib-blob-grant-v1:"` 域分离两类令牌互不可冒用），在 `Server` 保存并导出 **`BlobGrantSigner() *blob.GrantSigner`**；
     - **`nib/server/blobs.go`**：
       - **封堵保留控制路径路由穿透**：在 `handleBlobPath` 中**先**匹配 `r.URL.Path == blobPresignPath`（`"/api/v1/blobs/presign"`）与 `r.URL.Path == blobGrantPath`（`"/api/v1/blobs/grant"`）：若 `r.Method != http.MethodPost` 一律直接返回 `405 METHOD_NOT_ALLOWED`（绝不穿透至 `handleBlobObject`）；`POST` 时经 `principal, ok := s.authenticateBearer(r)` 鉴权并注入上下文分别分发至 `handlePresignBlob` 与 `handleCreateBlobGrant`；
       - **`handleCreateBlobGrant`（`POST /api/v1/blobs/grant`）**：
         1. **先鉴权后检查可用性**：先调 `requireMutateRole(w, r)`（`readonly` 返 `403 FORBIDDEN_ROLE`），再检查 `s.cfg.BlobStore != nil`（`503 BLOB_STORE_UNAVAILABLE`）；
         2. 严格解码 `client.CreateBlobGrantRequest`（`DisallowUnknownFields` + 尾随 EOF 检查 + `maxBlobRequestSize` → 失败返 `400 INVALID_BLOB_REQUEST`）；
         3. 解析 `ownerNS, _, ok := blob.ParseNamespaceKey(req.Key)`（非 `ns/<ns>/<rel>` 返 `400 INVALID_BLOB_REQUEST`），校验 `principal.AllowsNamespace(ownerNS)`（越权返 `403 FORBIDDEN_NAMESPACE`）；
         4. 校验 `req.TargetNamespace` 为合法单段命名空间、`req.SHA256 = strings.TrimSpace(req.SHA256)`（非空时须满足 `blob.IsValidSHA256Hex`），且 `req.TTL >= 0 && req.TTL <= blob.MaxBlobGrantTTL`（`0` 默认 `blob.DefaultBlobGrantTTL`，其余返 `400 INVALID_BLOB_REQUEST`）；
         5. 调用 `s.blobGrantSigner.Mint(...)` 签发并返回 `200 OK` + `client.CreateBlobGrantResponse`；
       - **升级 `handlePresignBlob`（`POST /api/v1/blobs/presign`）实施统一 Grant 验签、TTL 截断与 S3 摘要强绑定**：
         - `principal := principalFromContext(r.Context())`（`nil` 返 `401 UNAUTHORIZED`）；
         - **统一 Grant 校验助手（凡 `req.GrantToken != ""`，在通配/本 NS/跨 NS 全分支一律执行；纯空白 `GrantToken` 同样 fail-closed 返 `403 FORBIDDEN_BLOB_GRANT`）**：
           1. 若 `req.Method == http.MethodPut` → 直接返 `403 FORBIDDEN_BLOB_WRITE`；
           2. 调 `s.blobGrantSigner.VerifyForAllowedNamespaces(req.GrantToken, req.Key, principal.AllowsNamespace, req.SHA256)`：`errors.Is(err, blob.ErrDigestMismatch)` 返 `400 DIGEST_MISMATCH`，其余失败（`ErrInvalidBlobGrant`/`ErrExpiredBlobGrant`/`ErrAccessDenied`）统一返 `403 FORBIDDEN_BLOB_GRANT`；
           3. 若 `claims.SHA256 != "" && req.SHA256 == ""` 则将 `req.SHA256 = claims.SHA256` 绑定；
           4. **TTL 上限截断（防过期逃逸）**：计算 `remaining := time.Unix(0, claims.Exp).UTC().Sub(s.now())`，若 `remaining <= 0` 返 `403 FORBIDDEN_BLOB_GRANT`，否则将最终 `ttl` 截断为 `min(ttl, remaining)`；
           5. **S3 `blob.Presigner` 摘要强绑定**：若此次 `GET`/`HEAD` 经过已验签 Grant 且 `claims.SHA256 != ""`，**强制经由 `s.presignLocal` 签发能力 URL**（由 `serveBlobGet`/`serveBlobHead` 在服务端对 `LocalStore` 与 `s3.Store` 均强制校验 `cap.SHA256`，零 TOCTOU 且不改 `blob.Presigner` 接口；无 Grant 或无摘要绑定的请求继续保持 `presignWithStore` 直出 S3 行为）；
         - **命名空间边界**：
           - 通配主体（`principal.IsWildcard()`）：保持 `blobs_test.go` 非 `ns/` 键兼容（若带 `GrantToken` 已受上述统一校验约束）；
           - 受限主体（`!principal.IsWildcard()`）：
             - `PUT`：必须满足 `ownerNS, _, ok := blob.ParseNamespaceKey(req.Key) && principal.AllowsNamespace(ownerNS)`，否则返 `403 FORBIDDEN_NAMESPACE`（旧兼容前缀绝不放行 `PUT`）；
             - `GET`/`HEAD`：依次放行 (a) 本 Namespace `ns/<allowed>/...`；(b) 已通过上述统一校验的跨 NS `GrantToken`；(c) 存在 `ns ∈ principal.Namespaces` 命中 `blob.MatchesLegacyCompatPrefix(req.Key, s.cfg.BlobLegacyReadPrefixes[ns])`；其余一律 fail-closed 返 `403 FORBIDDEN_NAMESPACE`；
     - **`cmd/nib/server_cmd.go`**：使用 `StringArrayVar` 新增可重复标志 `--blob-legacy-read-prefix`（`<ns>=<prefix>`，杜绝逗号拆分歧义）；**在初始化 `BlobStore`/`daprhost` 之前**以 `strings.Cut(raw, "=")` + 单段 `<ns>` 校验 + `blob.ValidateLegacyCompatPrefix` 解析并注入 `server.Config.BlobLegacyReadPrefixes`。
  3. **`nib/client` 冻结线协议 DTO 与全量安全测试**：
     - 在 `nib/client/types.go` 为 `PresignBlobRequest` 新增 `GrantToken string \`json:"grant_token,omitempty"\``，并冻结如下精确线协议结构体：
       ```go
       type CreateBlobGrantRequest struct {
           Key             string        `json:"key"`
           TargetNamespace string        `json:"target_namespace"`
           SHA256          string        `json:"sha256,omitempty"`
           TTL             time.Duration `json:"ttl,omitempty"`
       }

       type CreateBlobGrantResponse struct {
           GrantToken      string    `json:"grant_token"`
           Key             string    `json:"key"`
           OwnerNamespace  string    `json:"owner_namespace"`
           TargetNamespace string    `json:"target_namespace"`
           SHA256          string    `json:"sha256,omitempty"`
           Mode            string    `json:"mode"`
           ExpiresAt       time.Time `json:"expires_at"`
       }
       ```
     - 在 `nib/client/client.go` 新增 `Client.CreateBlobGrant(ctx context.Context, req CreateBlobGrantRequest) (*CreateBlobGrantResponse, error)` 调用 `POST /api/v1/blobs/grant`；
     - 新增 `nib/blob/namespace_test.go`、`nib/server/blob_grant_test.go` 与 `nib/client/blob_grant_test.go`：覆盖键解析/穿越拦截、`ValidateLegacyCompatPrefix` 与 `MatchesLegacyCompatPrefix` 拒绝 `""`/`"/"`/`"ns"`/`"ns/"`/`"ns/sofa/"`/`"*=runs/"`、域分离防 `cap` 与 `grant_token` 互冒、5 步验签（含 `ErrAccessDenied`/`ErrExpiredBlobGrant`/`ErrDigestMismatch`/`Exp <= 0`/空 `TargetNS`）、`GET`/`PUT /api/v1/blobs/{grant,presign}` 返回 `405`、`handleCreateBlobGrant` 先 `403` 后 `503`、TTL 截断不越过 `claims.Exp`、`fakePresigningStore` 验证带 `claims.SHA256` 的 Grant 走 `presignLocal` 强校验摘要、按 NS 隔离的兼容前缀与既有 `blobs_test.go` 全绿。
- **严禁触碰的禁区**：
  - 严禁修改 `nib/blob.Store` / `nib/blob.Presigner` 既有接口签名或引入跨租户 CAS 共享存储；
  - 严禁让 `BlobLegacyReadPrefixes` 接受 `"ns"`/`"ns/"` 前缀或放行任何 `PUT` 写入；
  - 严禁在本片修改 `nib/worker/*` 或 `cmd/nib/worker_cmd.go`（由紧邻分片 `292b` 完成）。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Create | `nib/blob/namespace.go` | 实现 `ParseNamespaceKey`/`NamespaceKey`/`ValidateLegacyCompatPrefix`/`MatchesLegacyCompatPrefix` 与域分离 HMAC-SHA256 `GrantClaims`/`GrantSigner` |
| Modify | `nib/model/task.go` | `L237-262` `ArtifactRef` 新增 `GrantToken` 并在 `Validate()` 严格校验可打印 ASCII `0x21..0x7e` 与 `<=4096B` 上限 |
| Modify | `nib/server/server.go` | `Config` 新增 `BlobLegacyReadPrefixes`（启动校验深拷贝）；复用 `signer.key` 构造并导出 `BlobGrantSigner()` |
| Modify | `nib/server/blobs.go` | 封堵 `/blobs/{presign,grant}` 非 `POST` 返回 `405`、新增 `handleCreateBlobGrant` 并升级 `handlePresignBlob`（统一 Grant 验签、TTL 截断、S3 摘要强绑定与 `ns/` 隔离） |
| Modify | `cmd/nib/server_cmd.go` | 以 `StringArrayVar` 新增 `--blob-legacy-read-prefix`（`<ns>=<prefix>`），在 `BlobStore` 初始化前校验并注入 `Config.BlobLegacyReadPrefixes` |
| Modify | `nib/client/types.go` | `PresignBlobRequest` 新增 `GrantToken`；冻结 `CreateBlobGrantRequest`/`CreateBlobGrantResponse` |
| Modify | `nib/client/client.go` | 新增 `Client.CreateBlobGrant` 调用 `POST /api/v1/blobs/grant` |
| Create | `nib/blob/namespace_test.go` | 覆盖 `ns/` 键解析/历史前缀纵深拦截、域分离签发与 5 步验签（含 `ErrAccessDenied`/`ErrExpiredBlobGrant`/`ErrDigestMismatch`） |
| Create | `nib/server/blob_grant_test.go` | 覆盖 `/blobs/grant` 与 `/blobs/presign`（`405`、`403` 先于 `503`、TTL 截断、`fakePresigningStore` 摘要强绑定与按 NS 兼容前缀隔离） |
| Create | `nib/client/blob_grant_test.go` | 覆盖 `Client.CreateBlobGrant` 与 `Client.PresignBlob` 携带 `GrantToken` 序列化及错误还原 |

---

## 3. 实施要点与验收门禁

1. **零存在性侧信道与密码学隔离铁律**：所有新增/修改生产函数严格满足 `funlen <= 80`、`gocognit <= 30`；`GrantSigner` 必须使用独立域前缀 `"nib-blob-grant-v1:"` 与 `hmac.Equal` 验签；`PUT` 绝不接受 `GrantToken` 或 `BlobLegacyReadPrefixes`；`MatchesLegacyCompatPrefix` 必须无条件拒绝 `ns/` 前缀键；带 Grant 的预签名 URL 有效期绝不超过 `claims.Exp`，且带摘要绑定的 Grant `GET`/`HEAD` 强制走 `presignLocal` 校验 `SHA-256`。
2. **验收命令**：
   - `go test -race ./nib/blob/... ./nib/model/... ./nib/server/... ./nib/client/... ./cmd/nib/...`
   - `go run ./cmd/nibboundary ./nib/...`
   - `go run ./scripts/check-go-quality.go`
