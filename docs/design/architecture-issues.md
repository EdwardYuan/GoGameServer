# GoGameServer 架构现状与问题分析

> 基线：`d1e98bb`。`go build ./...` 和 `go test ./...` 通过；未运行真实多进程链路。本文记录已核对的现状，实施顺序见 [改进方案](improvement-plan.md)。

## 服务拓扑：具备连接骨架，尚未形成业务闭环

单个二进制按服务类型和索引启动 `gate`、`proxy`、`game`、`dbserver` 或 `login`。目标主链路是 `客户端 ↔ Gate ↔ Proxy ↔ Game`。Gate 和 Game 都主动拨号到 Proxy 并发送 `InternalProxySync`；Proxy 用服务名关联连接。能拨号和发送握手，不等于能完成业务往返。

| 环节 | 当前行为与缺口 |
|---|---|
| 客户端 ↔ Gate | 对外 gnet 监听仍按内部帧解析；没有客户端 TCP 拆帧与会话绑定。当前下行进入空实现 `SendToGame`，并未写回客户端。 |
| Gate ↔ Proxy | Gate 能写入主动拨出的 `proxyConn`，但没有读循环，收不到 Proxy 通过同一连接发来的回包。 |
| Proxy ↔ Game | Proxy 转发时使用 `InternalProxyToGame`，Game 的 `OnMessageReceived` 却只分发 `CMD_INTERNAL_PLAYER_*`，不处理前者。也没有可用的业务回包入口。 |
| Game 会话 | `NewClient` 未初始化 `Rev`、`closeChan`，未设置 `PlayerSessionId` 就写入 map；`Start` 同步执行长循环。`Agent.handle` 尚无业务处理。 |

启动也是闭环的一部分：`Game.Start` 在连接 Proxy 前强制连接 Gate 和 DB；`bin/StartGameServer.sh` 先启动依赖 Proxy 的 Gate，再启动 Proxy。`run.StartServer` 在 `Start()` 后返回，CLI 没有统一等待和信号退出流程。DB 只接受一次连接，`Run` 在首个 tick 或 default 分支返回的是 goroutine；`SysLoggerFatal(nil, ...)` 不会终止进程。Login 是 RabbitMQ 演示消费者，CacheServer 尚未接入主链路。

## 协议：两条线上契约，而不是三套可替换格式

| 边界 | 现有契约 | 待补齐 |
|---|---|---|
| 客户端 ↔ Gate | `src/protocol` 的消息布局是 `headerLen(2B) + header + body`；固定头前 8 字节为小端 `MsgID` 和 `Seq`，各为 `int32`。协议号注册表负责按 ID 构造消息，业务契约在 `src/game/pb`，示例号为 `4001/4002`。Game 已有 `protocol.ParseEvent` 接收整帧的入口。 | `headerLen` 只描述头部，不是总长度。TCP 接入仍需外层定界和大小限制。 |
| Gate ↔ Proxy ↔ Game | `src/codec` 的 19 字节服务帧承载 `ProtoInternal`。信封 `Cmd` 用于内部路由，`SessionId` 用于回程；`Data` 可承载完整客户端协议消息。服务帧已有 gnet 和字节切片两种解码入口。 | 帧头 `Cmd` 是 `uint8`，与信封 `int32` 冗余且范围不同；高值不能直接交给 `EncodeMessage`。解决方法是分清协议层，不是把客户端 `MsgID` 填进服务帧头。 |

`InternalProxyToGame` 当前值是 `2`；`2000000+` 的 `CMD_INTERNAL_PLAYER_*` 是现有框架内部玩家事件常量，不是客户端业务号段。`network/` 才是旧网络实现，但 `Client` 和 `Agent` 仍引用它的 `Session`，迁移调用方之前不能直接删除。客户端和服务间虽都默认使用 protobuf，但各自序列化的是不同层的数据，不能把一方的可插拔配置当成另一方的线上协商。

## 连接、发现与并发

- Proxy 的握手连接表决定当前能向谁发包；etcd 的 `services/{name}` 保存实例地址等元数据。当前注册是无租约的一次性 Put，Proxy 周期性重写自己的记录；没有 watch，宕机实例不会自动从注册表摘除。旧的 `global.RegisterService` 定义还在。
- Gate/Game 没有成体系的断线重连和连接心跳，Proxy 缺少随连接关闭清理绑定的流程。Gate/Proxy 按帧异步提交工作，不能依赖 TCP 到达顺序来保证握手先于业务处理；队列满也没有统一行为。
- Game 已有网络读循环向业务循环投递的骨架，但 `clients` 写入的锁不一致，`AgentManager` 也没有明确的并发所有权。会话资源谁创建、谁写入、谁关闭，应先于业务扩展确定。
- RPC 只有内部命令和 `proto/internal.proto` 中的预留，没有请求关联、超时或服务端处理语义。配置口径不统一，也缺少可重复的进程启动说明。

现有测试覆盖 codec、客户端协议、注册数据格式和 Proxy 的部分辅助逻辑，不覆盖 Gate/Game 接入、TCP 转发、etcd 自动摘除或断线恢复。第一优先级应是可重复启动并验证真实消息往返，而不是先扩展基础设施。
