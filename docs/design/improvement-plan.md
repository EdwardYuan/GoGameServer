# GoGameServer 改进方案与开发步骤

> 目标：把“能跑通 demo 的骨架”演进为“众多游戏可直接在其上开发业务的通用框架”。
> 问题诊断详见 [architecture-issues.md](architecture-issues.md)，本文不重复论证，只给路径。

## 总体路线

按依赖关系分六个里程碑，每个里程碑结束都有一个**可验证的交付物**，未完成前不进入下一个：

```mermaid
flowchart TD
    M1["M1 消息格式收敛<br/>帧头/信封/两层模型"] --> M2["M2 统一 ServiceBus<br/>连接/握手/重连/心跳"]
    M2 --> M3["M3 客户端闭环<br/>gate 上行/下行"]
    M3 --> M4["M4 服务发现可用<br/>etcd lease + watch"]
    M4 --> M5["M5 RPC 补齐<br/>Seq 关联 + 超时"]
    M5 --> M6["M6 业务扩展点<br/>handler 注册机制"]
    M0["M0 清理遗留<br/>删 network/ + src/protocol/"] -.-> M1
```

原则：

1. **不引入 gRPC**：在现有帧协议 + protobuf 之上补 Seq 关联即可，保持“自定义序列化 or protobuf”可插拔的一致性；
2. **每步都有测试**：格式和协议类改动必须先写编解码/回环测试；
3. **旧路径立即删除**：每个里程碑合并前删干净被替代的旧代码，不允许两套并存（当前三套格式并存就是教训）。

## M0：清理遗留（半天）

**目标**：把概念收敛到一套，避免新游戏接入时面对三选一。

| # | 步骤 | 说明 |
|---|------|------|
| 0.1 | 删除 `network/` 顶层包 | 旧自研 Session/Processor，读逻辑空壳、大段注释代码，无调用方 |
| 0.2 | 删除 `src/protocol/` 包 | 2 字节头 + 反射分发的另一套格式，与实际传输格式不一致 |
| 0.3 | 修正 `game.Client.run()` | 去掉 `protocol.ParseProtobufEvent` 调用，改用 `codec.FrameCodec` 拆帧 |
| 0.4 | 删除 `global.RegisterService` 旧路径 | 与 `service_common.RegisterService` 并存两套，保留后者 |
| 0.5 | `go build ./...` + 全部测试通过 | 验证删除无隐性依赖 |

**验收**：仓库内只剩 `src/codec` 一套线上格式；`grep -r "ParseProtobufEvent\|network\." src/` 无结果。

## M1：消息格式收敛（2–3 天）

**目标**：定义清晰的两层消息模型，解决帧头 Cmd 与信封 Cmd 的冲突。

### 1.1 定义两层消息模型（写入文档 + 代码）

```
【传输层帧】 FrameCodec 负责边界，头部只含路由所需的最小信息
  ServerMessageHead: Flag(1) | PieceFlag(1) | Cmd(1→2字节或删) | DataLength(8) | OnLineIdx(8)

【信封层】 ProtoInternal 负责服务间路由，Body 序列化后作为帧的 Payload
  Cmd(路由命令 int32) | Src(来源服务) | Dst(目标服务) | Data(内层业务消息字节)

【业务层】 客户端/游戏业务消息，完整命令号空间（2000000+）
  只存在于信封的 Data 内，或在客户端链路直接作为帧 Payload
```

### 1.2 帧头改造（二选一，推荐 A）

- **方案 A（推荐）**：**删除帧头 Cmd 字段**，路由命令完全由信封层携带。帧头变纯传输层（长度 + 分片），职责最清晰，且帧头缩小 1 字节；
- 方案 B：帧头 Cmd 扩为 2 字节（uint16），与信封 int32 仍不一致，不解决根因。

### 1.3 明确命令号空间（写入 `src/pb/commands.go` 注释 + 常量区）

```
0–1023       框架内部路由命令（InternalGateToProxy 等，现有 iota）
1024–199999  框架保留
2000000+     业务命令（各游戏自定义，建议按 100000 一段分配）
```

### 1.4 修复 game 侧命令分发

`OnMessageReceived` 改为：先解信封拿到路由命令，`InternalProxyToGame` 时再解内层 `Data` 取业务命令，进入业务分发。补一条 `gate→proxy→game→proxy→gate` 的回环测试用例。

**验收**：新增 `codec` 帧头编解码往返测试；`go test ./src/...` 通过；业务命令号 2000000+ 的消息能被 game 正确解出并进入分发函数（先用 mock handler 验证）。

## M2：统一 ServiceBus（3–5 天）

**目标**：封装“连接管理 + 握手 + 重连 + 心跳 + 按名路由”，game 不再手写 `netLoop`，gate/proxy/game 共用。

### 2.1 新建 `src/service_common/bus/` 包

```go
type ServiceBus interface {
    Connect(name string) error              // 按服务名拨号（查 etcd 或静态配置）
    Send(dst string, env *ProtoInternal) error  // 按名路由
    OnMessage(func(env *ProtoInternal))      // 注册接收回调（投递到服务自身 Run 循环）
    Close()
}
```

### 2.2 实现要点（按步骤）

| # | 步骤 | 说明 |
|---|------|------|
| 2.1 | 连接与握手 | 主动方 Dial 后自动发 `InternalProxySync`，被动方绑定 name→conn；逻辑从 `service_gate` 抽出复用 |
| 2.2 | 断线重连 | 指数退避（1s→30s 封顶），重连后重发握手；期间 Send 返回错误或入待发队列（先返错，简单） |
| 2.3 | 心跳 | 心跳消息命令号 + 周期发送 + 超时判死（连续 3 个周期无响应标记断开） |
| 2.4 | 接收循环 | 统一用 `codec.FrameCodec` 拆帧，替换 game 手写 `netLoop` 累积缓冲 |
| 2.5 | 迁移三个服务 | gate/proxy/game 的内部连接全部改走 ServiceBus，删除各自手写拨号/拆帧代码 |
| 2.6 | 拆帧逻辑注入 | ServiceBus 的接收循环也复用 codec 拆帧（`FrameCodec` 不再绑定 gnet，提供 `io.Reader` 版本） |

**验收**：新增集成测试——拉起 proxy + 两个业务服务进程，kill 掉其中一个，观察另一个在退避后自动重连并恢复消息收发；`grep -r "netLoop" src/` 无结果。

## M3：客户端闭环（3–4 天）

**目标**：客户端能通过 gate 发消息到 game 并收到回包——框架可用性的第一条验收标准。

| # | 步骤 | 说明 |
|---|------|------|
| 3.1 | 定义客户端协议 | 客户端帧不含信封（客户端直连 gate，无服务间路由需求）：帧头 + 业务消息序列化字节；命令号即业务命令 |
| 3.2 | gate 按连接区分流量 | `OnTraffic` 中区分：已握手的内部连接（服务）走信封解析，客户端连接走客户端协议；用握手标志位或独立监听端口区分（推荐独立端口） |
| 3.3 | 实现上行 | gate 收到客户端消息 → 包上信封（Src=gate, Dst=game, Data=原始业务字节）→ 经 ServiceBus 发 game |
| 3.4 | session↔conn 绑定 | 客户端鉴权后（可先用简单 token）建立 sessionId→gate 连接的映射，消息携带 sessionId 以便回程路由 |
| 3.5 | 实现下行 | game 回包 → 信封 Dst=gate + Data 含 sessionId → gate 查映射找到客户端连接发回；实现 `SendToGame`，删除现在的直接丢弃 |
| 3.6 | 端到端测试 | 写一个 TCP 模拟客户端：连 gate → 发业务消息 → 断言收到 game 的回包 |

**验收**：`go test ./src/service_gate/` 含一条端到端用例（可用回环地址拉真实进程）；手动 `run gate 1` + `run proxy 1` + `run game 1` + 模拟客户端脚本验证闭环。

## M4：服务发现可用（2–3 天）

**目标**：实例宕机自动摘除，路由表自动更新，达到生产可用。

| # | 步骤 | 说明 |
|---|------|------|
| 4.1 | lease 注册 | `RegisterService` 改为 etcd lease（TTL 建议 10s）+ `KeepAlive`，进程退出（正常/被杀）后 key 自动过期 |
| 4.2 | watch 机制 | ServiceBus 增加 `Watch(prefix)`，基于 etcd `Watch` 维护本地服务表（替代握手连接表作为拨号来源） |
| 4.3 | 连接表与 etcd 合一 | 握手连接表作为缓存，etcd 作为权威；拨号前先查本地表，miss 再查 etcd |
| 4.4 | 删除 Proxy 的 20s 重写心跳 | 由 lease KeepAlive 替代 |
| 4.5 | 优雅退出 | 所有服务收到 SIGTERM 时主动 Deregister + 关闭 ServiceBus；`run.go` 统一安装信号处理 |

**验收**：集成测试——注册服务后 kill 进程，断言 etcd key 在 TTL 内消失且订阅方的本地表同步移除；正常退出时立即摘除。

## M5：RPC 补齐（3–4 天）

**目标**：在消息传递之上加请求/响应关联，不引 gRPC。

| # | 步骤 | 说明 |
|---|------|------|
| 5.1 | 协议定义 | `RPCMessage`: Seq(uint64) | Cmd(int32) | Data；请求用 `InternalRPCRequest`，响应用 `InternalRPCResponse` 路由命令 |
| 5.2 | 客户端库 | `src/rpc/` 提供 `Call(dst, cmd, req, resp, timeout)`：自增 Seq、入 pending map、ch 等待响应；收到响应按 Seq 唤醒 |
| 5.3 | 超时与清理 | pending 项带 timer，超时返回 ErrTimeout 并清理；进程退出时全部唤醒返回错误 |
| 5.4 | 服务端侧 | Run 循环收到 `InternalRPCRequest` 后回调注册的 handler，自动包响应回源（信封 Src/Dst 反转） |
| 5.5 | 语义保证 | 明确 at-most-once（超时响应可能仍在路上），文档写清重试由调用方负责 |

**验收**：`src/rpc` 单测覆盖正常/超时/并发 100 请求；跨进程集成测试拉两个服务互调成功。

## M6：业务扩展点（3–5 天）

**目标**：新游戏只注册 proto + handler，不碰框架代码——“众多游戏可直接开发业务”的达成条件。

| # | 步骤 | 说明 |
|---|------|------|
| 6.1 | handler 注册机制 | `service_game` 暴露 `RegisterHandler(cmd int32, h Handler)`，替换现在 switch 字符串分发；`handler.go` 里已有接口定义，接线即可 |
| 6.2 | Agent 生命周期 | 实现 `Agent.handle`：按 sessionId 绑定 agent，登出销毁；`AgentManager` 加锁或改 sync.Map |
| 6.3 | 业务示例游戏 | 在 `src/sample_game/`（新目录）用纯注册方式实现一个最小玩法（如登录 + 心跳 + 一条业务消息回显），作为框架用法 living 文档 |
| 6.4 | 客户端 SDK 起点层 | gate 侧提供消息路由到 agent 的完整链路后，补一个 Go 测试客户端封装（连 gate、序列化、收发），供后续各语言客户端参考协议 |
| 6.5 | 脚手架 | `cmd new-game <name>` 生成目录骨架 + proto 模板 + handler 注册样板 |

**验收**：`sample_game` 不 import 任何框架内部实现细节（只 import 公开 API），完整跑通 M3 的端到端用例。

## 里程碑之外（随做随清，不单独立项）

- `handleFrame` 的 `go func + pool.Submit` 双层嵌套改单层；
- `clients` map 的锁统一（`NewClient` 绕锁直写问题）；
- `MsgChan` 背压策略（满时计数 + 日志，不阻塞 worker）；
- `SysLoggerFatal` 改返回错误，崩溃只留给不可恢复的启动期错误；
- 配置读取收敛到全局 `config` 包一种方式；
- dbserver/login/CacheServer 三个半成品：M6 之后按业务需要激活，不在本计划内。

## 风险与决策点

| 决策 | 选项 | 建议 |
|------|------|------|
| 帧头 Cmd 去留 | 删除 vs 扩 2 字节 | 删除（M1 方案 A），一次改到位 |
| RPC 实现 | 自建 Seq 关联 vs gRPC | 自建，保持序列化可插拔一致性；gRPC 依赖已在 go.sum 但引入即分裂 |
| 客户端端口 | 与内部端口共用 vs 独立 | 独立，避免 `OnTraffic` 里区分逻辑的复杂度 |
| RabbitMQ 去留 | 保留 login 消费 vs 移除 | 移入 M6 后的“可选接入”章节，主流链路纯 TCP，降低理解成本 |

## 总工期估算

M0(0.5d) + M1(3d) + M2(5d) + M3(4d) + M4(3d) + M5(4d) + M6(5d) ≈ **24.5 人日**（单人全职，含测试）。
M0–M3（打通信道 + 客户端闭环）约 12.5 人日，是框架“能演示”的最小可用版本；M4–M6 是“能对外”的通用化条件。
