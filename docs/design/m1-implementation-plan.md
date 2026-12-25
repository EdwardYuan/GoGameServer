# M1 实施计划：真实 TCP 业务往返

目标：用同一构建产物运行 Proxy、Gate、Game。客户端经 Gate 发送一条已注册的游戏消息，原连接收到内容正确、`Seq` 不变的响应；并发客户端不串包，已关闭会话的回包不会误投。见 [改进方案](improvement-plan.md#m1打通一条真实业务往返)。

## 0. 确认 M0 前置

M1 验收所需的 M0 前置已接入真实 CLI：`StartServer` 在前台等待退出信号，Game 只连接 Proxy，Gate 和 Proxy 等监听就绪后才报告启动完成。进程测试使用临时端口和配置，并等待 Proxy 确认 Gate 与 Game 已握手。demo 仍启动 etcd，不启动 DB、Login、RabbitMQ 或 CacheServer。见下方[复现命令](#真实进程验收命令)。

## 1. 定稿并测试客户端 TCP 定界

- 在 `src/protocol` 增加客户端 TCP 拆帧和封帧辅助函数，不改现有 `Message.Encode/Decode`、`MsgID` 或 `Seq`。线上布局为 `uint32 LE 长度 | 原客户端消息`；长度只计后续字节，即现有 `uint16 LE headerLen | 8 字节头 | protobuf body`。长度范围为 10 字节至 240 KiB（含边界），为内部帧现有的 255 KiB 消息体上限预留路由信封空间。
- Gate 收到不完整帧时等待剩余字节；一次读取有多帧时逐帧处理。长度越界立即关闭该连接，不等待或分配声明长度的内容；连接提前关闭时不投递残帧。长度合法但内层无法解码或 `MsgID` 未注册时，Game 记录并丢弃，不回包。本阶段不新增错误消息协议。
- 单测先锁定字节布局、长度边界、分片长度头、分片消息体、粘包和超长声明。旧 TCP 客户端和新 Gate 不兼容，demo 客户端与 Gate 同步更新；服务间帧头保持不变。

## 2. 接通 Gate 与 Proxy 的双向路由

统一沿用 `ProtoInternal` 和既有命令，不新造信封。`proto/internal.proto` 已追加 `string Src = 5` 并重新生成 Go 文件。Proxy 从已握手的连接绑定得出来源，不信任发送方填入的 `Src`；`Dst` 始终是目标服务名。M1 要求三个服务同步部署，不承诺旧节点混跑。

| 跳段 | `Cmd` | `Dst` |
| --- | --- | --- |
| Gate → Proxy | `InternalGateToProxy` | `game_1`（M1 固定目标） |
| Proxy → Game | `InternalProxyToGame` | 目标 Game |
| Game → Proxy | `InternalGameToProxy` | 请求的 `Src`，即来源 Gate |
| Proxy → Gate | `InternalProxyToGate` | 来源 Gate |

- **Gate**：公开监听端只拆客户端帧，去掉外层长度后把原消息放入 `Data`。Gate 指定目标 Game，不从客户端读取内部路由信息。为 `proxyConn` 补读取循环；内部回包按 `SessionId` 查连接，在写回时恢复客户端长度前缀。握手和后续内部写入在同一连接上串行化。
- **Proxy**：移除这条路径逐帧起 goroutine 再交给工作池的乱序入口。按同连接收帧顺序处理绑定和投递；拒绝未绑定或角色不符的业务帧，仅向已绑定的目标转发。连接关闭时移除该连接自己的绑定。使用有界投递，不让满队列阻塞 gnet 回调；队列满时记录并关闭来源内部连接，不隐式重放。
- **就绪**：测试必须观察 Proxy 已完成 Gate/Game 绑定，而不是把端口监听或 TCP 拨通当成业务就绪。优先复用 M0 的可观测就绪机制；若只观察到监听，就补可观测的绑定事件作为测试屏障，不靠固定 `sleep`。

## 3. 完成最小业务处理及会话生命周期

- Gate 是客户端连接与 `SessionId` 绑定的唯一所有者：接受连接时分配，关闭时解绑；同一 Gate 进程内不复用 ID。查不到活会话就丢弃回包，写入失败也不重试至其他连接。Game 用请求的 `Src + SessionId` 作为回程地址，不能用 `Seq` 找连接。
- Game 在 `OnMessageReceived` 增加 `InternalProxyToGame` 分支，用 `src/protocol` 解出业务消息，再按 `MsgID` 查最小 handler。首个 handler 使用已注册的 `Person`（`4002`）做原样回显，复用 `Seq`，不改变 `4001/4002` 的类型绑定。
- 回显不持有玩家状态，不创建持久 `Client`、Agent 或每客户端 goroutine，因此不进入现有登录循环。旧登录路径和 `network.Session` 保留，但不作为 demo 运行依赖，也不宣称已经修复。自动重连、同名 Gate 重启后旧回包隔离、鉴权和持久化不在本次验收范围。

## 4. 验收顺序与交付

1. **协议单测**：锁定步骤 1 的线上格式与多帧行为。
2. **连接和路由测试**：握手帧与首条业务帧在同一次写入中仍按顺序处理；拒绝未绑定来源；验证四跳路由命令及来源 Gate；用可控制的回包时机测试「关闭旧会话 → 接入新客户端 → 注入旧回包」，断言丢弃而非误投。
3. **真实进程测试**：构建同一个二进制，使用临时配置启动 etcd → Proxy → Gate/Game。提交可复用的 Go 测试客户端；至少两个客户端并发发送相同 `Seq`、不同内容的 `Person`，分别断言消息类型、内容与 `Seq`。使用读写期限和明确就绪条件，失败保留子进程日志，退出时清理所有子进程。
4. **合并前检查**：运行 `go build ./...`、`go test ./...` 和 `go test -race ./...`。真实进程测试需单独启用；只通过基础命令不算 M1 完成。

建议按「协议与单测 → 双向路由及回显 → 进程测试与复现说明」三个可独立审查的变更提交；M0 前置独立处理。

### 真实进程验收命令

在 Linux 或 macOS 上，把 `etcd` 3.5.x 加入 `PATH`，从仓库根目录运行：

```sh
GOGAMESERVER_M1_E2E=1 go test ./src/run -run '^TestM1CLI$' -count=1 -v
```

测试构建一次 CLI，使用临时配置和本地端口启动 etcd、Proxy、Gate 和 Game，不需要 DB、Login、RabbitMQ 或 Redis。Proxy 确认 Gate 和 Game 已握手后，两个 TCP 客户端并发发送相同 `Seq`、不同内容的 `Person` 请求，各自校验原样回显。测试还检查三个服务收到 `SIGTERM` 后正常退出、监听端口可复用，以及缺少 Proxy 时 Gate 会明确报错退出。失败时打印子进程日志。
