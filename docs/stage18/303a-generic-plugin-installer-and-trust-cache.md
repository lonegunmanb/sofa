# 分片 303a：多平台 `model.PluginRef` 与通用验签/内容寻址安装器 `nib/plugin/installer`

> **上位规范**：执行本分片前必须通读 [nib-extraction-readiness-and-versioned-plugins-design.md](./nib-extraction-readiness-and-versioned-plugins-design.md)（§1、§3.1）。
> **所属阶段**：Stage 18 Track B（共享集群版本化插件体系第 1 片）
> **前置依赖**：无（可与 Track A 并行）。
> **工作量预算**：`C=3 (stdlib-only 多平台 model.PluginRef / 规范化段边界白名单 TrustPolicy + PluginFetcher / 内容寻址 CacheStore + singleflight.DoChan + 缓存命中 SHA256 复验), B=2 (nib/model 纯模型边界 + nib/plugin/installer 与 nib/harness/installer 复用边界), L=1 (复用 nib/harness/installer 压缩包防 Zip-Slip 解压原语), S=3 (异构 OS/Arch 平台解析与缺失 fail-closed / 并发下载取消隔离 / 缓存命中防篡改复验), G=0 => SWU=9`（上限 `<=12`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：建立跨 OS/Arch 异构集群安全的不可变插件描述符与通用缓存安装器（**明确延后密码学签名至后续阶段，不做未接线死字段**）：
  1. **在 `nib/model` 定义零外部依赖的多平台 `PluginRef`（新建 `nib/model/plugin_ref.go`）**：
     - 严格遵守 `nib/model` **仅导入 Go 标准库**的铁律；
     - 定义：
       - `PluginAsset`：`SHA256 string`（必填 64 位小写 hex）、`URL string`（可选直链，须归属于 `Source` 或由 `PluginFetcher` 按规范推导）、`BinaryName string`（可选，默认取 `Source` 末段）；
       - `PluginRef`：`Source string`、`Version string`（精确版本，拒绝 `~>` / `>=` / `*` 等浮动约束）、`Assets map[string]PluginAsset`（键为 `os_arch` 如 `linux_amd64`、`linux_arm64`、`darwin_arm64`、`windows_amd64`）；
     - 提供纯函数 `Validate()`（规范化 `Source`：小写 host、禁止 scheme/userinfo/query/fragment/`..`/`//`）、`AssetForPlatform(goos, goarch string) (PluginAsset, error)` 与段边界匹配函数 `MatchAllowedSource(source string, allowed []string) bool`（严格 `source == a || strings.HasPrefix(source, a+"/")`）。
  2. **实现通用插件安装与内容寻址缓存（新建 `nib/plugin/installer/{policy.go,fetcher.go,cache.go}`）**：
     - **`TrustPolicy`**：`AllowedSources []string`（严格调用 `model.MatchAllowedSource`）、`Offline bool`、`DownloadTimeout time.Duration`（默认 `2m`）；
     - **`PluginFetcher` 接口与默认 HTTP/File 实现**：支持直接二进制或 `.zip`/`.tar.gz` 归档，复用 `nib/harness/installer` 的有界解压与 `os.OpenRoot` 防 Zip-Slip / 拒绝符号链接保护；当 `PluginAsset.URL` 非空时强制校验 `https://`（仅允许在单测中通过注入自定义 `PluginFetcher` 覆盖）、校验 URL host + 路径前缀归属规范化 `PluginRef.Source`，并在 HTTP Client 上配置 `CheckRedirect` 拒绝跨源或非 HTTPS 重定向（防 SSRF）；
     - **`CacheStore`**：
       - 缓存路径固定为 `<CacheDir>/<sanitized-source>/<version>/<os_arch>/<sha256>/<binary>`；
       - 使用 **`singleflight.DoChan` + 独立超时下载上下文**（避免调用方 A 取消上下文误杀调用方 B 的在途下载）；
       - 落盘前全量校验 `SHA256` 并设为只读可执行（`0555`），**每次缓存命中加载前同样复验二进制 `SHA256`** 防本地磁盘篡改/投毒；
       - `Offline: true` 且未命中缓存时直接返回 `ErrPluginNotCachedOffline`。
  3. **`nib/harness/installer` 复用共用防 Zip-Slip 解压与校验原语**：
     - 抽出或复用公共有界解压工具，保持 `nib/harness/installer` 既有全部单测 100% 兼容。
- **严禁触碰的禁区**：
  - 严禁让 `nib/model` 导入任何非标准库包；
  - 严禁在 `PluginRef` 中引入未接线的 `Signature`/`TrustedPublicKeys` 死字段；
  - 严禁在单测中访问外网（全部下载测试走本地 `httptest.NewServer`）。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Create | `nib/model/plugin_ref.go` | stdlib-only `PluginRef`、`PluginAsset`、`Validate`、`AssetForPlatform`、`MatchAllowedSource` |
| Create | `nib/model/plugin_ref_test.go` | 覆盖浮动版本拒止、路径段边界前缀防绕过（`org-evil`）、异构平台查找与非法字符校验 |
| Create | `nib/plugin/installer/policy.go` | `TrustPolicy`（规范化白名单、Offline、下载超时与 Fail-Closed 校验） |
| Create | `nib/plugin/installer/fetcher.go` | `PluginFetcher` 接口、HTTP/本地归档拉取与防 Zip-Slip/符号链接有界解压 |
| Create | `nib/plugin/installer/cache.go` | 内容寻址 `CacheStore`、`singleflight.DoChan` 取消隔离与缓存命中 `SHA256` 复验 |
| Create | `nib/plugin/installer/installer_test.go` | 覆盖白名单拒止、SHA256 篡改（下载期+缓存命中期）、并发取消隔离、Zip-Slip 拒止与离线模式 |
| Modify | `nib/harness/installer/installer.go` | 复用公共有界解压/校验原语（保持外部 API 零破坏） |

---

## 3. 实施要点与验收门禁

1. **防绕过单测铁律**：必须测试 `AllowedSources: ["github.com/lonegunmanb"]` 拒绝 `github.com/lonegunmanb-evil/sofa-executor`；必须测试篡改已缓存二进制文件后二次加载立即校验失败。
2. **验收命令**：
   - `go test -race ./nib/model/... ./nib/plugin/installer/... ./nib/harness/installer/...`
   - `go run ./cmd/nibboundary ./nib/...`
   - `go run ./scripts/check-go-quality.go`
