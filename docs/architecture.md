# GoGameServer 当前架构

本文依据当前代码与 CLI 实现整理（基线提交 `45ae4a7`）。GoGameServer 是一个消息驱动的 Go 游戏服务端：Gate 接入客户端，Proxy 按内部服务名转发消息，Game 在单业务循环中管理会话与玩法状态，Login 负责认证，DB 负责持久化。服务发现、实例注册和玩家归属由 etcd 维护。

## 1. 运行架构

```mermaid
flowchart LR
    C["游戏客户端"]

    subgraph ACCESS["接入层"]
        G["Gate gate_1<br/>TCP 接入、连接绑定固定 Game"]
    end

    subgraph ROUTE["内部路由"]
        P["Proxy proxy_1<br/>握手连接表 + 有界转发队列"]
    end

    subgraph SERVICE["业务与支撑服务"]
        M["Game game_1<br/>业务循环：会话 / Agent / Player / 房间"]
        L["Login login_1<br/>凭证校验与 Ed25519 票据"]
        D["DB dbserver_1<br/>存储分发 / 事务 / 调用权限"]
    end

    subgraph STORE["持久化"]
        MY[("MySQL 8.4<br/>默认 backend")]
        BB[("bbolt players.db<br/>显式演示 backend")]
    end

    E[("etcd<br/>services/ 注册与发现<br/>player-owners/ 玩家归属")]

    C <-->|"TCP：客户端协议帧"| G
    G <-->|"GateToProxy / ProxyToGate"| P
    P <-->|"ProxyToGame / GameToProxy"| M
    P <-->|"AuthRequest / AuthResponse"| L
    P <-->|"ProfileRequest / ProfileResponse<br/>含类型化 operation"| D

    D -->|"默认或 backend=mysql"| MY
    D -.->|"backend=bbolt"| BB

    G -.->|"watch：选择 Game"| E
    M -.->|"watch：选择 Login/DB；事务 Claim 归属"| E
    G -.->|"租约注册"| E
    P -.->|"租约注册"| E
    M -.->|"租约注册"| E
    L -.->|"租约注册"| E
    D -.->|"租约注册"| E
```

实线表示业务消息与数据流，虚线表示服务发现、注册和玩家归属。五个角色都由同一个可执行文件以 `GoGameServer run <角色> <实例编号>` 启动为独立进程，另提供 `GoGameServer migrate` 执行 MySQL schema 迁移。`scripts/local-stack.sh` 默认显式使用 bbolt 演示；生产默认使用 MySQL。仓库中保留的 `network/`、`CacheServer` 和旧 RabbitMQ `LoginGate` 不属于当前 CLI 主链路。

| 角色 | 当前职责 |
| --- | --- |
| Gate | 接受客户端 TCP 连接，按客户端帧解析请求并分配内部 `RequestId`，保留客户端 `Seq`。首次成功入队后，该连接的后续请求和断线通知固定发往同一 Game。从 etcd 目录选择目标 Game。 |
| Proxy | 维护各服务通过握手绑定的连接表，按来源与目标角色转发内部消息；无法路由、超时或队列满时返回路由失败；不执行业务，也不按玩家分片。 |
| Game | 在单业务循环中处理登录、会话、`Agent`、`Player`、房间和客户端 handler；通过 Proxy 调用 Login 和 DB；认证后向 etcd 事务声明玩家归属。 |
| Login | `auth.mode="login"` 时按配置的令牌摘要验证凭证，签发绑定 Game、随机数和有效期的 Ed25519 票据；每个 Game 自行验签，不保存在线状态。 |
| DB | `dbserver` 持有 MySQL 连接池或显式选择的 bbolt 文件，按接收顺序在单工作协程执行存档事务；支持注册领域存储操作并校验允许调用的 Game 实例；运行中不执行 DDL。 |

Proxy 只按当前握手连接表判断可达性；etcd 目录只用于选择候选实例，目录中存在某实例不代表 Proxy 当前能向它送达。内部链路通过 `ProxyLink` 维护单条出站连接，带握手确认、心跳和断线重连；服务注册使用 etcd 租约并随租约确认更新就绪状态。

## 2. 代码分层与关键组件

```mermaid
flowchart TB
    MAIN["src/main/main.go"] --> CMD["src/cmd/root.go<br/>run / migrate / 配置与探针参数"]
    CMD --> RUN["src/run<br/>角色组装、信号退出、健康探针、指标"]
    RUN --> GATE["src/service_gate"]
    RUN --> PROXY["src/service_proxy"]
    RUN --> GAME["src/service_game + src/game/demo"]
    RUN --> LOGIN["src/service_login"]
    RUN --> DB["src/service_db"]
    GATE --> COMMON["src/service_common<br/>ProxyLink / Directory / Registration<br/>PlayerOwnership / Listener / Metrics / mTLS"]
    PROXY --> COMMON
    GAME --> COMMON
    LOGIN --> COMMON
    DB --> COMMON
    GATE --> PROTO["src/protocol + src/codec + src/pb<br/>客户端帧、内部信封、协议注册表"]
    PROXY --> PROTO
    GAME --> PROTO
    LOGIN --> PROTO
    DB --> PROTO
    GAME --> DOMAIN["src/game<br/>AgentManager / Agent / Player / PlayerStore"]
    DB --> STORE["MySQL（database/sql）或 bbolt"]
    COMMON --> ETCD["etcd v3"]
```

- **协议分两层**：客户端到 Gate 使用 TCP 长度前缀 + `protocol` 客户端消息帧；Gate↔Proxy↔Game/Login/DB 使用 `codec` 的 `ProtoInternal` 服务帧信封，携带 `Cmd`、目标/来源实例、`RequestId`、截止时间和客户端载荷。
- **业务扩展入口**：先在 `protocol` 注册 Protobuf 消息号，再在 Game 启动前用 `RegisterClientHandler` / `RegisterPlayerHandler` 注册；`src/game/demo` 注册了 `Person` 回显、`AddressBook` 和双人房间示例。
- **持久化扩展入口**：DB 在启动前通过 `RegisterStorageOperation` 注册操作名、允许来源和处理器；Game 通过 `CallStorageOperation` 与类型化客户端经现有 Proxy 链路调用，不直接接触 SQL。

## 3. 登录、认证、归属与首次读档

```mermaid
sequenceDiagram
    participant C as 客户端
    participant G as Gate
    participant P as Proxy
    participant M as Game
    participant E as etcd
    participant L as Login
    participant D as DB
    participant S as MySQL/bbolt

    C->>G: Login（credential，非零 Seq）
    G->>P: InternalGateToProxy（RequestId、ClientSeq、准入截止）
    P->>M: InternalProxyToGame
    opt auth.mode = login
        M->>P: InternalAuthRequest（credential + 随机数）
        P->>L: 按目标实例转发
        L-->>P: 签名 AuthTicket（Game、随机数、有效期 10 秒）
        P-->>M: InternalAuthResponse
        Note over M: 验签并核对 Game、随机数和有效期
    end
    opt 认证成功且启用会话归属
        M->>E: 事务 Claim player-owners/<player>
        E-->>M: 归属本 Game 或 player_owned_elsewhere
    end
    opt storage.mode = db 且需要首次加载或旧会话已过期
        M->>P: InternalProfileRequest（Load）
        P->>D: 转发到 storage.target
        D->>S: 按 player_id 读取昵称和版本
        S-->>D: 空存档或当前资料
        D-->>P: ProfileResponse
        P-->>M: 返回昵称和版本
    end
    Note over M: 认证与归属检查通过后绑定会话<br/>同一 Game 接管时撤销旧连接并复用 Agent/Player
    M-->>P: InternalGameToProxy（LoginResult 或 Rejection）
    P-->>G: InternalProxyToGate
    G-->>C: 按原 Seq 回包
```

- `auth.mode="demo"` 使用注入的本地验证函数；`auth.mode="login"` 必须经 Proxy 调用 Login 并验签，Login 不可用时不会回退到 Demo。
- 玩家归属是 etcd 中独立于服务租约的持久记录：首次认证通过的事务决定归属，之后存档加载失败、断线、会话过期或 Game 重启都不会撤销归属。其他 Game 返回 `player_owned_elsewhere`，不会自动转发。
- 每个 Game 最多并发 64 次认证和 64 个玩家存档任务；认证单次限时 2 秒，存档调用限时 2 秒，Gate 转发的请求带 5 秒准入截止时间。
- 会话与 `Agent`/`Player` 只在 Game 内存中：断线后保留 30 秒重连窗口，空闲 5 分钟过期，过期后重建；房间状态同样不持久化。

## 4. 请求路径与类型化存储操作

普通客户端请求沿原路往返。Gate 为每个请求分配递增 `RequestId` 并保留客户端 `Seq`；Proxy 根据连接绑定的服务名校验来源和目标角色；Game 在业务循环中执行 handler，成功、拒绝或主动推送均按原 `RequestId`/`Seq` 回包。主动推送使用 `Seq = 0`。链路上明确的路由拒绝发生在业务开始前，表示请求未执行；链路中断或未收到响应时结果未知，框架不会自动重试。

```mermaid
flowchart LR
    H["Game 玩法或存档 handler"] -->|"CallStorageOperation / PlayerStore"| SC["storageClient<br/>ProfileRequest"]
    SC --> RPC["serviceRPC<br/>RequestId 关联、截止时间、随机起始编号"]
    RPC --> PX["Proxy<br/>来源连接绑定 + 按目标转发"]
    PX --> DQ["dbserver_1<br/>ServiceDB 单工作协程队列"]
    DQ -->|"已注册 operation 且来源 Game 在允许列表"| OP["StorageHandler(ctx, profileStore, payload)"]
    OP --> PF["profileStore<br/>Load / Save / Close"]
    DQ -->|"空 operation：内置玩家存档"| PF
    PF --> DB[("MySQL 默认<br/>player_profiles + schema_version")]
    PF -.->|"显式演示"| BB[("bbolt players.db")]
    DQ --> RESP["ProfileResponse / RouteFailure"]
    RESP --> PX --> RPC --> H
```

- **内置玩家存档**：`GetProfile`/`SetName` 通过 `storageClient.Load/Save` 访问 `profileStore`。`SetName` 在 DB 事务内比较 `expected_revision` 并递增版本，提交成功后才由 Game 更新 `Player` 并回复 `Profile`；同版本同内容的重发返回已提交结果，旧版本返回 `profile_conflict`。
- **领域操作**：DB 启动前注册操作及其允许来源；`ServiceDB` 仅按来自 Proxy 连接绑定的 `Src` 与已注册操作表分发，处理器在同一事务内完成领域写入。未注册操作、未授权来源、带旧存档字段的混合请求都会被拒绝。
- **一致性边界**：框架不提供自动重试、跨库事务、事务句柄或通用 SQL 接口；超时或断链后调用方可携带原业务幂等键/预期版本重试，或先读取核对。MySQL 是默认后端，bbolt 仅作显式本地演示且故障时不回退。

## 5. 状态与扩容边界

| 状态 | 所在位置 | 生命周期与约束 |
| --- | --- | --- |
| 服务实例目录 | etcd `services/` | 各实例以租约注册；发现侧通过 watch 维护本地快照。目录存在实例不代表 Proxy 当前能送达。 |
| 玩家归属 | etcd `player-owners/` | 首次认证通过后的事务确定；不随服务租约、会话或进程重启清除。当前只用于登录归属检查，不自动赋予 DB 写入权。 |
| 客户端连接与固定路由 | Gate 内存 | 连接首次成功入队后固定指向选中的 Game，不因发现变化改投；空闲超时或最长存活后关闭。 |
| 待处理认证/存档任务 | Game 内存 + 协程 | 停机时取消未完成登录，并限时收集已受理的存档结果；确认结果前不更新内存状态。 |
| 会话、`Agent`、`Player`、房间 | Game 内存 | 重启后重建；房间 ID 和版本只在单个 Game 内有意义；会话过期触发清理回调。 |
| 玩家资料 | DB 后端（MySQL 默认 / bbolt 显式） | MySQL 需部署时显式迁移并检查 `schema_version`；保留同一数据库可恢复已确认存档。 |

当前可以运行多个 Gate/Game，但不提供透明负载均衡、自动迁移、跨 Game 房间或故障接管。Game 的归属检查只约束登录实例；DB 的版本控制防止旧版本覆盖新版本，但尚未校验写入方是否拥有玩家归属。固定分区、故障接管和写入权校验属于后续设计，见[多实例归属说明](design/m8-ownership.md)与[持久化设计](design/persistence-design.md)。

## 6. 部署与运维

- **本地拓扑**：`scripts/local-stack.sh` 按 `etcd → Proxy → Login → DB → Game → Gate` 启动，停止时逆序；默认客户端入口为 `127.0.0.1:8890`，脚本配置显式使用 bbolt。默认关闭 HTTP 探针，设置 `GGS_HEALTH_BASE_PORT` 后各进程依次使用连续端口提供 `/livez`、`/readyz` 和 `/metrics`。
- **生产存储**：MySQL 为默认后端，`GoGameServer migrate` 使用 `GGS_MYSQL_DSN` 执行版本化迁移；`dbserver` 在启动时检查连接、schema 版本和表可读后才会连接 Proxy 与注册 etcd，失败不接流量也不回退。迁移与运行分别使用部署注入的凭证环境，不写入仓库。
- **安全**：etcd 可启用 TLS 与服务端认证，私有 CA 通过 `GGS_ETCD_CA_FILE` 注入；Proxy 内部链路可通过 `GGS_PROXY_TLS=mtls` 启用双向 TLS，并校验证书 URI SAN 与握手声明的实例名一致。客户端到 Gate 的 TCP 链路默认不加密。
- **存活、就绪与停机**：`/livez` 反映 HTTP 探针可响应；`/readyz` 还要求未处于摘流、etcd 租约确认有效、本地监听与 Proxy 链路就绪，以及各自依赖候选可用。`SIGTERM` 触发摘流并撤销注册；停止顺序为 Gate → Game → DB/Login → Proxy → etcd，已受理的在途请求由各服务按自身排空窗口尽力完成。
- **协议扩展**：先在 `protocol` 注册 Protobuf 类型和消息号，再在 Game 注册 handler；需要登录态、房间或定向推送时可参考[双人房间示例](../src/game/demo/rooms.go)。完整接口与失败语义见[客户端协议与 Game handler](game-handlers.md)。

相关文档：[本地部署](local-deployment.md) · [客户端协议与 Game handler](game-handlers.md) · [持久化设计](design/persistence-design.md) · [MySQL 持久化开发计划](design/mysql-persistence-implementation-plan.md)。
