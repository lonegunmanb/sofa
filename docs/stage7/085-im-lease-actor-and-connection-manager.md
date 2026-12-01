# 分片 085：`IMLeaseActor` 短回合排他租约与 `IMConnectionManager` 进程级单活连接池

## 1. 目标与边界

1. 新建 `internal/actor/imlease`（`ActorType = "IMLeaseActor"`，`ActorID = "{channel_id}"`）：严格遵守 Dapr Actor 单线程短回合契约（**零后台协程、零网络连接**），通过持久化状态存储原子读写实现默认 `15s` TTL 的分布式排他租约（`AcquireOrRenew`、`Release`、`Inspect`），单调递增 `LeaseEpoch` 杜绝脑裂。
2. 新建 `internal/im/manager`（`IMConnectionManager`）：挂载于 `sofa server` 进程生命周期，每 `5s` 对已启用渠道对账续租：
   - **按需受控解密**：仅在当前实例成功持有租约时，才调用 `ConfigActor.ResolveSecretRefs` 解密拉取机器人凭据启动 `Provider.Run`；
   - **热更新与配置旋转**：发现 `ConfigHash` 变化（如管理员旋转了 Bot Token 或修改了渠道配置）时，优雅停止旧 `Provider` 并用新凭据重建连接；
   - **失锁 `2s` 强断与抖动退避**：续租超时或返回 `Granted = false` 时立即取消 `connCtx` 并在 `2s` 上限内退出，彻底阻断双活；连接异常断开（含 Telegram `409 Conflict` / 企微 `Replaced`）时执行 `2s -> 4s -> 8s`（上限 `30s`，带 `±20%` 随机抖动）指数退避重连；
   - **优雅停机秒级移交**：`Close()` 时主动调用 `IMLeaseActor.Release` 归还本机持有的全部租约，使存活副本在下一轮巡检无需等待 15 秒即可接管。
3. 提供出站发送路由入口与渠道实时连接状态快照（供 `086` 通知协调器及 `092` `GET /api/v1/im/channels` 健康指示灯查询）。

**前置依赖**：`082`, `083`。

---

## 2. 涉及包与文件清单（严格限定 6 个文件）

- `internal/actor/imlease/types.go`（新增）
- `internal/actor/imlease/actor.go`（新增）
- `internal/actor/imlease/actor_test.go`（新增）
- `internal/im/manager/manager.go`（新增）
- `internal/im/manager/manager_test.go`（新增）
- `internal/im/manager/failover_integration_test.go`（新增，`//go:build integration`）

---

## 3. 保姆级实现细则与防坑约束

### 3.1 `IMLeaseActor` 状态与契约（`internal/actor/imlease/{types.go,actor.go}`）

```go
package imlease

import "time"

const (
    ActorType       = "IMLeaseActor"
    DefaultLeaseTTL = 15 * time.Second
    leaseStateKey   = "im_lease_v1"
)

type LeaseState struct {
    ChannelID      string    `json:"channel_id"`
    HolderServerID string    `json:"holder_server_id"`
    ConfigHash     string    `json:"config_hash"`
    LeaseEpoch     uint64    `json:"lease_epoch"`
    ExpiresAt      time.Time `json:"expires_at"`
    UpdatedAt      time.Time `json:"updated_at"`
}

type AcquireOrRenewReq struct {
    ServerID   string        `json:"server_id"`
    ConfigHash string        `json:"config_hash"`
    TTL        time.Duration `json:"ttl"`
}

type AcquireOrRenewResp struct {
    Granted        bool      `json:"granted"`
    HolderServerID string    `json:"holder_server_id"`
    LeaseEpoch     uint64    `json:"lease_epoch"`
    ExpiresAt      time.Time `json:"expires_at"`
}

type ReleaseReq struct {
    ServerID   string `json:"server_id"`
    LeaseEpoch uint64 `json:"lease_epoch"`
}

type ReleaseResp struct {
    Released bool `json:"released"`
}
```

- **裁决不变量**：
  - `AcquireOrRenew`：
    1. 若状态为空、`state.HolderServerID == ""` 或 `!now.Before(state.ExpiresAt)`（即 `now >= ExpiresAt`，旧持有者已过期/主动释放）：将 `LeaseEpoch` 加 `1`，设置 `HolderServerID = req.ServerID`、`ConfigHash = req.ConfigHash`、`ExpiresAt = now.Add(ttl)`，落盘后返回 `Granted: true`；
    2. 若 `state.HolderServerID == req.ServerID`（同一持有者续租）：保持 `LeaseEpoch` 不变（若 `ConfigHash` 改变则更新 `state.ConfigHash`），刷新 `ExpiresAt = now.Add(ttl)`，落盘后返回 `Granted: true`；
    3. 若被其他未过期 `HolderServerID` 持有：**不改状态**，直接返回 `Granted: false, HolderServerID: state.HolderServerID, LeaseEpoch: state.LeaseEpoch, ExpiresAt: state.ExpiresAt`。
  - `Release`：仅当 `state.HolderServerID == req.ServerID && (req.LeaseEpoch == 0 || state.LeaseEpoch == req.LeaseEpoch)` 时清空 `HolderServerID = ""` 并令 `ExpiresAt = now`，防止迟到的旧 Epoch 释放请求误拆新主租约！
  - `SetStateManager` 严格对齐 `ConfigActor` 模式（支持 `daprhost.NewActorStateManager` 动态绑定与单测内存 `StateManagerContext` 注入）。

### 3.2 `IMConnectionManager` 监督器防坑细则（`internal/im/manager/manager.go`）

1. **周期与超时参数（支持 `Config` 注入以便单测毫秒级验证）**：
   - `ReconcileInterval` 默认 `5 * time.Second`；`LeaseTTL` 默认 `15 * time.Second`；`StopGraceTimeout` 默认 `2 * time.Second`；`RenewRPCDeadline` 默认 `3 * time.Second`。
2. **严防续租卡死造成双活（Critical Deadlock/Split-Brain Guard）**：
   - 每个活跃 `managedChannel` 记录本地 `localDeadline = resp.ExpiresAt.Add(-2 * time.Second)`（安全提前量 `2s`）！
   - 即使某次 `AcquireOrRenew` 网络抖动失败，只要当前时间一旦到达 `localDeadline` 仍未成功续上新租约，本机**不等下一次 5s 定时器**，立即主动取消 `connCtx` 停止 `Provider.Run`，确保在远端 `ExpiresAt` 到期把租约判给新副本**之前**，旧副本已经断开 Socket！
3. **指数退避与抖动（Jittered Backoff）**：
   - `Provider.Run` 非正常退出时（`ctx.Err() == nil`），记录 `LastError`（经脱敏回调处理，绝不把 URL 中的 Telegram Bot Token 明文写进 `LastError`！）并将状态置为 `Reconnecting`；
   - 按 `base = 2s * 2^attempt`（封顶 `30s`）乘以 `[0.8, 1.2]` 随机系数等待（若连续稳定运行超过 `60s` 则重置 `attempt = 0`）。
4. **渠道健康状态输出（`ChannelRuntimeStatus`）**：
   - 提供 `Statuses(ctx) map[string]ChannelRuntimeStatus` 返回 `{ChannelID, HolderServerID, LeaseEpoch, Connected, State: "connected"|"standby"|"reconnecting"|"disabled"|"error", LastError, UpdatedAt}`，供 `GET /api/v1/im/channels` 合并展示。

---

## 4. 必测 TDD Red → Green 用例清单

1. **`TestIMLeaseActorExclusivityExpiryAndEpochFencing`（Tier 1）**：
   - `server-A` 获取租约（`epoch=1`），未过期前 `server-B` 抢锁返回 `Granted: false`；`server-B` 伪造 `Release` 无效；时钟推进超过 `15s` 后 `server-B` 抢锁成功且 `epoch=2`；此时迟到的 `server-A` 携带旧 `epoch=1` 调用 `Release` 被忽略，不破坏 `server-B` 租约。
2. **`TestConnectionManagerSingleActiveHotReloadAndLeaseLossPreemption`（Tier 1）**：
   - 启动两个共享同一 `IMLeaseActor` 的 `IMConnectionManager`（`mgrA`、`mgrB`）与计数型假 `Provider`：
     1. 断言任意时刻全局活跃 `Provider` 连接数恒 `<= 1`，且处于 `standby` 的 `mgrB` **从未调用 `ResolveSecretRefs` 解密密钥**；
     2. 更新 `ConfigHash`（模拟旋转 Token），断言持有者先关旧连再建新连，活跃数不超 `1`；
     3. 模拟 `mgrA` 网络隔离无法续租，断言 `mgrA` 在 `ExpiresAt` 到来前提前断连，随后 `mgrB` 平滑接管；
     4. 调用 `mgrB.Close()`，断言主动 `Release` 租约后 `mgrA`（恢复网络后）在单轮心跳内立即接管。
3. **`TestDualDaprdIMLeaseFailoverIntegration`（Tier 2，`//go:build integration`）**：
   - 基于真实本地 `daprd` State Store 验证双实例切换过程零双活重叠。
