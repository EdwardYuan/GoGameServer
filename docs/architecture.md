# GoGameServer 当前架构

本文以 `3fb71c9` 的 CLI 和本地完整部署为基线。GoGameServer 是一个消息驱动的 Go 游戏服务端。Gate 接入客户端，Proxy 转发内部消息，Game 持有玩家会话和房间状态；Login 负责认证，DB 负责持久化，etcd 负责服务发现和玩家归属。

## 1. 运行架构

```mermaid
flowchart TD
    C["游戏客户端"] <-->|"TCP：帧头与 Protobuf 消息"| G["Gate：客户端接入"]
    G <-->|"请求、回包、推送与断线通知"| P["Proxy：内部消息路由"]
    P <-->|"游戏消息与内部调用"| GM["Game：业务循环、会话、房间"]
    P <-->|"认证请求与签名票据"| L["Login：凭证验证"]
    P <-->|"存档读取与版本化写入"| D["DB：玩家存档"]
    D --> B["bbolt：players.db"]
    G -.->|"发现目标 Game"| E["etcd：服务注册与玩家归属"]
    GM -.->|"发现 Login 和 DB；检查玩家归属"| E
```

实线表示业务数据流，虚线表示发现和归属检查。五个角色均以租约向 etcd 注册，图中仅画出 Gate 和 Game 的查询关系。etcd 目录用于选目标；目标此刻能否收包，由 Proxy 的握手连接表和实际路由结果决定。

| 角色 | 当前职责 |
| --- | --- |
| Gate | 接受客户端 TCP 连接。选择配置指定的 Game；未指定时，要求目录中只有一个 Game。首次成功入队后，后续请求和断线通知都发往同一实例。 |
| Proxy | 管理内部连接，按目标实例转发消息；无法路由时可返回拒绝。不执行业务，也不做玩家分片。 |
| Game | 分发客户端消息，管理登录、会话、`Agent`、`Player` 和房间。业务 handler 在 Game 的业务循环中同步执行，不应长时间阻塞。 |
| Login | 启用独立认证时验证凭证、签发短期内部票据，由 Game 验证。独立认证故障时不会回退到 Demo。 |
| DB | 启用存档时独占打开 bbolt 文件，按玩家 ID 读写资料；版本检查和写入在同一事务内完成。 |

各角色由同一个可执行文件以 `GoGameServer run <角色> <实例编号>` 启动为独立进程。当前[ CLI 组装入口](../src/run/run.go#L57-L74)只支持 `proxy`、`gate`、`game`、`login` 和 `dbserver`。旧 RabbitMQ 示例不属于这条主链路，本地完整玩法也不依赖 Redis 或 MySQL。

## 2. 登录与游戏请求

```mermaid
sequenceDiagram
    participant C as 客户端
    participant G as Gate
    participant P as Proxy
    participant M as Game
    participant L as Login
    participant E as etcd
    participant D as DB

    C->>G: Login，携带凭证和 Seq
    G->>P: 转发到选定的 Game
    P->>M: 投递登录请求
    opt 启用独立认证
        M->>P: 请求认证
        P->>L: 投递认证请求
        L-->>P: 返回签名票据
        P-->>M: 返回票据，由 Game 验证
    end
    opt 认证通过
        M->>E: 事务检查或创建玩家归属
    end
    opt 归属检查通过、启用存档且需要首次加载
        M->>P: 读取玩家存档
        P->>D: 按玩家 ID 查询
        D-->>P: 返回昵称和版本
        P-->>M: 返回存档
    end
    Note over M: 成功后建立或接管会话
    M-->>P: LoginResult 或拒绝
    P-->>G: 转发响应
    G-->>C: 按原 Seq 回包
```

- **普通请求与推送**：Gate 分配内部 `RequestId`，保留客户端 `Seq`。Game 的普通回复按原请求返回；房间业务也可以向指定玩家主动推送。
- **失败与重试**：明确的路由拒绝表示请求尚未开始执行业务；断链或未收到响应时，不能判断请求是否已执行。框架不会自动重试。结果未知的存档写入可按原预期版本和昵称重发，或先读取存档核对。
- **同实例接管**：玩家在原 Game 重新登录时，旧连接失效，仍有效的 `Agent` 和 `Player` 可被复用。归属指向其他 Game 时返回 `player_owned_elsewhere`，不会自动转发。

实现入口：[登录与存档加载](../src/service_game/login.go#L86-L138)、[会话绑定](../src/service_game/sessions.go#L93-L141)、[Proxy 路由](../src/service_proxy/service_proxy.go#L109)。

## 3. 状态与扩容边界

| 状态 | 所在位置 | 生命周期与约束 |
| --- | --- | --- |
| 服务实例目录 | etcd `services/` | 随服务注册租约维护；目录存在实例不代表 Proxy 当前能送达。 |
| 玩家归属 | etcd `player-owners/` | 首次认证通过后的成功事务可确定归属。后续存档加载失败、断线、会话过期、Game 重启或注册租约过期都不会清除归属。 |
| 客户端连接和路由 | Gate 内存 | 连接固定指向选中的 Game，不因发现变化而改投。 |
| 会话、`Agent`、`Player`、房间 | Game 内存 | 重启后重建；房间 ID 和版本只在单个 Game 内有意义。 |
| 玩家资料 | DB 的 bbolt 文件 | 当前存档包含昵称和版本。`SetName` 检查 `expected_revision`，DB 提交成功后 Game 才更新内存并确认。保留同一数据库文件可恢复已确认的存档。 |

当前能运行多个 Game，但不提供透明负载均衡、自动迁移、跨 Game 房间或故障接管。DB 的版本控制防止旧版本覆盖新版本，不检查写入方是否拥有玩家归属。固定业务分区和故障接管属于后续设计，见[多实例归属说明](m8-ownership.md)。

## 4. 部署与运维

- **本地拓扑**：`scripts/local-stack.sh` 按 `etcd → Proxy → Login → DB → Game → Gate` 启动，停止时逆序。默认客户端入口为 `127.0.0.1:8890`。
- **健康与指标**：启用 HTTP 探针后可访问 `/livez`、`/readyz` 和 `/metrics`。就绪会检查角色依赖，停机摘流时变为不可就绪；就绪不保证每一笔请求都能送达。
- **传输安全**：本地默认使用回环明文 TCP。手动部署可为 etcd 启用 TLS 和访问控制，为 Proxy 内部链路启用 mTLS；两者都不会给客户端到 Gate 的连接加密。
- **业务扩展**：先在 `protocol` 注册 Protobuf 类型和消息号，再在 Game 注册 handler。需要登录态、房间或定向推送时，可参考[双人房间示例](../src/game/demo/rooms.go)。

相关文档：[本地部署](local-deployment.md) · [客户端协议与 Game handler](game-handlers.md)。
