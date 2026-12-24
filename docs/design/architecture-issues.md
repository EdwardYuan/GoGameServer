# GoGameServer 架构现状与问题分析

> 来源：2025-05 全量源码通读（`network/`、`src/` 各服务、`proto/`、测试）。
> 构建 `go build ./...` 通过；`codec`、`service_common`、`service_proxy` 测试通过。
> 本文档是改进方案（见 [improvement-plan.md](improvement-plan.md)）的事实基础。

## 1. 总体形态：单二进制、多服务进程

项目是一个**单二进制多服务**框架：`main → cobra CLI → run.StartServer` 按 `run <服务类型> <索引>` 启动五种服务（`src/run/run.go`），配置经 viper 读入全局 `config` 包。这使部署运维很轻：一个二进制 + 参数即可横向扩任意服务实例。

目标拓扑是一个经典的游戏服三层结构：

```mermaid
flowchart TD
    C["客户端"] --> Gate["gate_N<br/>(gnet 监听客户端端口)"]
    Gate -- "net.Dial + InternalProxySync 握手" --> Proxy["proxy<br/>(gnet 监听, 中心路由)"]
    Game["game_N<br/>(netLoop 自建拆帧)"] -- "net.Dial" --> Proxy
    Game -- "net.Dial (未使用)" --> DB["dbserver"]
    Game -- "net.Dial (未使用)" --> Gate
    Login["login<br/>(RabbitMQ 消费者)"] --> MQ["RabbitMQ"]
    Proxy --> Etcd["etcd<br/>services/{name} → JSON"]
    Gate & Game -. "注册" .-> Etcd
```

但**实际打通的链路只有 gate↔proxy↔game 这一段**：

- Gate 主动 Dial Proxy 并发 `InternalProxySync` 握手，Proxy 将连接绑定到服务名（`src/service_proxy/service_proxy.go`）；
- Proxy 作为 gnet 服务端，持有 `ServiceConnections map[name]gnet.Conn` 做 name→conn 路由；
- Game 也 Dial Proxy，用裸 `net.Conn` + 自写 `netLoop` 累积缓冲拆帧（`src/service_game/service_game.go`）；
- Gate 的 gnet 监听本应面向客户端，但 `OnTraffic` 只解析内部帧（`InternalGateToProxy`/`InternalProxyToGate`），**客户端上行路径未实现**；下行回包走到 `SendToGame` 后直接丢弃（`src/service_gate/service_gate.go`）——**客户端收发包的闭环目前没有打通**；
- dbserver 的 `Run` 循环首个 tick/default 分支即 `return`，服务启动后立刻退出（`src/service_db/service_db.go`）；login 是 RabbitMQ fanout 的演示性消费者；CacheServer 只有类型定义。

## 2. 编解码层：框架中最成熟的部分

`src/codec` 是最近重构的核心，分层正确且清晰：

```
TCP 字节流
  └─ FrameCodec（帧边界）── 19 字节 ServerMessageHead + Body
       Head: Flag(1) | PieceFlag(1) | Cmd(1) | DataLength(8) | OnLineIdx(8)，小端
  └─ Serializer（Body 序列化，可插拔）
       ├─ ProtobufSerializer（默认，proto.Marshal）
       └─ MsgSerializer（自定义二进制: Cmd|SessionId|DstLen|Dst|DataLen|Data）
```

这正是“自定义序列化 or 默认 protobuf”目标的落点：`Serializer` 接口 + 全局默认 + `SetDefaultCodecScheme` 按名称切换（`src/codec/serializer.go`）。帧拆包基于 gnet 的 `Peek/Discard`，带 `ServerMaxReceiveLength`（255KB）上限校验和 `ErrIncompletePacket` 半包语义，`codec_test.go` 覆盖了这两种序列化与帧边界，质量不错。

**两个结构性问题需要指出：**

1. **帧头 `Cmd` 只有 1 字节（uint8）**，而信封 `ProtoInternal.Cmd` 是 int32。内部路由命令（iota 0–7）没问题，但业务命令从 `2000000` 起（`src/pb/commands.go`），`EncodeMessage` 会直接报错拒绝（`src/codec/codec_msg.go`）。帧头 Cmd 与信封 Cmd **信息冗余且范围不一致**。
2. **信封套娃**：客户端业务消息被包进 `ProtoInternal.Data`，外层信封 Cmd 是路由命令、内层才是业务命令。Game 侧 `OnMessageReceived` 用的是**外层**的 `msg.Command`（恒为 `InternalProxyToGame=3`）去 switch 业务命令（`src/service_game/service_game.go`），永远匹配不上 `2000000+`——这不是笔误，是消息层次没有定义清楚的症状。

## 3. 通信方式：消息传递为主，RPC 仅有预留

- **消息传递**已实现：进程内 `chan`（`MsgChan`/`recvChan`/`Client.Rev`/`agent.Recv`）+ 进程间 TCP 帧协议。
- **RPC 未实现**：`InternalRPC` 命令号、`RPCMessage`/`RPCData` 空 proto 都已预留，但没有请求/响应关联机制（Seq↔pending map↔超时）。目前所有服务间交互都是单向异步消息。
- **RabbitMQ** 只接入了 login 的演示消费，未进入主流；`go.sum` 里已有间接的 grpc 依赖，方向未定。
- `src/protocol` 包（2 字节头长 + 反射分发表的另一套格式）和顶层 `network/` 包（旧自研 Session/Processor，读逻辑实际是空壳，大段注释代码）是**两套历史遗留**，与 codec 帧协议并存未收敛，game 的 `Client.run()` 仍在调用 `protocol.ParseProtobufEvent` 去解析 `protocol.Decode` 格式的数据——与链路上实际传输的格式并不一致。

## 4. 服务发现：etcd，格式统一但无租约

`service_common` 把注册收敛为 `services/{name} → JSON ServerInfo`（id/name/type/ip/port），有测试覆盖，这是好的收敛。但：

- `RegisterService` 是**一次性 Put，无 lease/TTL**（`src/service_common/registry.go`），Proxy 心跳只是每 20s 重写自己的 key。**服务宕机后 etcd 里的实例不会被摘除**，对通用框架这是硬缺口；
- 无 watch 机制，Proxy 的 `QueryChan` 查询结果是 TODO，实际路由依赖握手连接表 `ServiceConnections` 和本地占位表 `Servers`；
- `global.RegisterService`（name→type 直写 etcd 的旧格式）与 `service_common.RegisterService` **并存两套**，旧路径未删。

## 5. 并发模型：与设计文档基本一致，细节有债

`src/design_microSvc.md` 设想“主循环主线程 / 网络主线程 / Actor 独立协程 / 微服务新协程”。现状：

- 每个服务一个 `Run` 循环从 channel 消费消息，业务收敛到单循环（网络 goroutine 只投递）——符合设计；
- gate/proxy 用 gnet 多核 + ants 池做 IO 侧并行；
- game 内 `Client → Agent` 是两级 channel 的类 Actor 模型（每玩家一个 agent 协程），这是正确的游戏服骨架；
- 债务：proxy/gate 的 `handleFrame` 是 `go func + pool.Submit` **双层嵌套**（多一层无意义 goroutine）；`AgentManager.Agents` 无锁、game 侧 `clients` 有锁但 `NewClient` 绕过锁直写；`MsgChan` 无背压策略（满则阻塞 ants worker）；多处以 `SysLoggerFatal` 直接崩进程而非返回错误。

## 6. 作为“通用框架”的差距清单

| # | 问题 | 影响 | 相关代码 |
|---|------|------|----------|
| 1 | 客户端上行/下行链路在 gate 处未实现（`SendToGame`/`SendToLogin` 空实现） | 框架演示闭环不通 | `src/service_gate/service_gate.go`, `src/service_gate/handler.go` |
| 2 | 帧头 Cmd(uint8) 与信封 Cmd(int32) 范围冲突 + 信封套娃 | 业务消息无法路由到 game 的命令分发 | `src/codec/messageHead.go`, `src/codec/codec_msg.go`, `src/pb/commands.go` |
| 3 | 三套消息格式并存（codec 帧 / protocol 2字节头 / network 旧包） | 概念混乱，新游戏接入无从选择 | `src/codec/`, `src/protocol/`, `network/` |
| 4 | 服务发现无 lease/watch，宕机实例不摘除 | 不能用于生产 | `src/service_common/registry.go` |
| 5 | 服务间连接无重连/心跳/统一管理（game 手写 netLoop，gate/proxy 走 gnet） | 断线即静默失联 | `src/service_game/service_game.go`, `src/service_gate/service_gate.go` |
| 6 | RPC 未实现（仅命令号与空 proto 预留） | “rpc 或消息传递”只兑现一半 | `src/pb/commands.go`, `proto/serviceToGame.proto` |
| 7 | 业务扩展点未闭环：`Agent.handle` 为空、事件分发靠 switch 字符串、`service_game/handler.go` 的 handler 接口未接线 | 新游戏无法“直接在框架上开发业务” | `src/game/agent.go`, `src/service_game/handler.go` |
| 8 | 配置读取混用两种方式（全局 config 包 vs 各服务直接 `viper.Sub`） | 配置口径不统一 | `src/config/config.go`, 各服务 |

## 7. 结论

这是一个方向正确、骨架清晰的早期框架——`codec` 层（帧/序列化分离、可插拔 Serializer）已经达到可复用质量，服务拓扑和 Actor 并发模型选型也对；但目前“通用”更多停留在目标层面：客户端链路未闭环、三套消息格式未收敛、服务发现无租约、RPC 未实现、业务扩展点还是空壳。最近的提交都在重构 codec 层，说明作者正在按“先打通信道”的顺序推进，格式收敛 + 统一 ServiceBus 是这条路线的自然下一步。
