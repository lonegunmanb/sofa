# 分片 194：多子网 Dapr + Toxiproxy + VersityGW 混沌脚手架与断网自检

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [nib-standalone-scheduler-decoupling-design.md](./nib-standalone-scheduler-decoupling-design.md)。
> **所属阶段**：阶段 A（现有系统测试、依赖图盘点与混沌脚手架基线）
> **前置依赖**：`193`。

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. 新建 `tests/chaos/composeutil`，自动探测并适配 `SOFA_CHAOS_COMPOSE`、`docker compose`、`podman compose` 或 `podman-compose`；
  2. 搭建多独立子网物理隔离的 Compose 混沌拓扑（详见设计文档 6.2–6.3 节）：
     - **多容器独立外部 `daprd`**：`cp-node`、`worker-1`、`worker-2` 各自拉起独立外部 `daprd`，显式配置 `--dapr-internal-grpc-listen-address=0.0.0.0` 与独立 `--dapr-internal-grpc-port`（不复用单机 `--dev` 的 `127.0.0.1` 绑定）；**禁用 `network_mode: "service:..."`** 保证 Docker 与 Podman 双兼容；
     - **多独立 Bridge 子网物理隔断**：将 `cp-node`、`worker-1`、`worker-2` 分别置于互不直通的独立子网（`cp_net`、`w1_net`、`w2_net`），**仅 `toxiproxy` 容器同时接入各子网充当唯一网络桥接点**，从 Linux 网络层彻底阻断直连旁路；
     - **官方服务发现 + Placement 代理别名**：Dapr 服务调用（控制面 `InvokeMethod("ping")` 调 Worker）使用 Dapr 官方 `consul`（预置 `DAPR_PORT` 元数据指向代理端口）或 `nameformat` 组件（严禁虚构不存在的 `dns` 组件）；Actor Placement 通过为宿主 `daprd` 设置 `DAPR_HOST_IP` 指向 `toxiproxy` 在对应子网上的代理别名，确保双向流量 100% 经过 `toxiproxy`；
     - **VersityGW 轻量 S3 网关**：接入 `ghcr.io/versity/versitygw`（`VGW_BACKEND=posix`、`VGW_PORT=:7070`、`VGW_HEALTH=/healthz`）；`cp-node` 的 `--s3-endpoint`（开启 `--s3-force-path-style`）指向 `http://toxiproxy:17070`（`toxi_vgw`），保证预签名 URL 的 SigV4 `Host` 签名与零凭据 Worker 访问地址一致；数据目录挂载支持 `xattr` 的原生命名卷（无 `xattr` 时显式配 `--sidecar /data/sidecar`），**严禁 `--nometa`**（保障 `X-Amz-Meta-Sofa-Sha256`、`X-Amz-Meta-Sofa-Size` 与 Multipart ETag 校验）；
     - **无物理 GPU 本机零后门测试桩**：在未预装嵌套 `docker`/`podman` CLI（满足 `internal/cli/worker_cmd.go:711` 纯 `host` 节点跳过 CDI 校验）的 `worker-1`/`worker-2` 容器内，以只读卷挂载 8 行 `/usr/local/bin/nvidia-smi` Shell 脚本输出虚拟卡 UUID（配合 `/tmp/gpu-fault` 触发 `deviceHealthLoop` 掉卡降级，并由执行器回传 `CUDA_VISIBLE_DEVICES` 断言租约级卡号隔离）；
  3. 编写并跑通 6.2 节**断网自检五项必跑行为断言**及 `toxi_vgw` 预签名读写验证。
- **严禁触碰的禁区**：
  - 严禁在生产代码中添加任何 `FAKE_GPU` 测试后门分支；
  - 严禁在阶段 A 提前修改 Actor 协议或抢跑阶段 D/F 功能；
  - 严禁使用 `network_mode: "service:..."` 或非官方 Dapr `dns` nameResolution 组件；
  - 严禁对 VersityGW 使用 `--nometa`。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Create | `tests/chaos/composeutil/*.go` | 自动探测 `SOFA_CHAOS_COMPOSE` / `docker compose` / `podman compose` / `podman-compose` 并封装生命周期管理 |
| Create | `tests/chaos/compose.yaml`（及 Dapr/Consul/Toxiproxy 配置文件） | 多独立子网（`cp_net`/`w1_net`/`w2_net`）、外部 `daprd`、`toxiproxy`、`versitygw`（`toxi_vgw`）编排清单 |
| Create | `tests/chaos/fixtures/nvidia-smi.sh` | 8 行只读挂载假 `nvidia-smi` 脚本（支持 `/tmp/gpu-fault` 掉卡触发） |
| Create | `tests/chaos/network_selfcheck_test.go` | 断网自检五项行为断言测试与 `toxi_vgw` 预签名 URL 读写测试 |

---

## 3. 核心契约与验收标准

1. 向 `toxi_w1_dapr` 注入断网黑洞时，断网自检五项行为断言 100% 通过：
   - ① Worker-1 主动上报的心跳确实停止更新；
   - ② 控制面发出的反向 `Ping` 确实失败；
   - ③ Worker-1 进程仍然存活并继续执行模拟计算；
   - ④ Registry 最终判定该 Worker 失联（`DEAD`）；
   - ⑤ 恢复网络后，旧 Worker-1 迟到的检查点与结算无法被采纳。
2. 通过 `toxi_vgw`（`http://toxiproxy:17070`）完成预签名 PUT/GET 与 `X-Amz-Meta-Sofa-Sha256`/`X-Amz-Meta-Sofa-Size`/Multipart ETag 校验。
3. `worker-1`/`worker-2` 通过只读挂载 `/usr/local/bin/nvidia-smi` 正确上报虚拟 GPU，涉及宿主机 `/dev/nvidia*` CDI 透传的测试在无卡机上显式 `t.Skip`。
4. 门禁验收：`go run scripts/check-go-quality.go` 全绿。
