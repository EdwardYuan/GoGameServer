# 接入 Game 客户端业务

在启动 Game 前，先通过 `protocol.RegisterType` 注册业务 protobuf 类型与协议号，再用 `GameServer.RegisterClientHandler` 将该协议号绑定到当前 Game 实例的处理函数。CLI 的组装示例见 `src/run/run.go`；`src/game/demo` 注册了 `Person`（4002）回显和 `AddressBook`（4001）联系人列表。后者只返回原顺序的姓名与 ID，不访问持久化数据。

处理函数接收已解码的 protobuf 消息，返回任意已注册的 protobuf 类型作为响应。Game 根据响应类型写入 `MsgID`，按原请求的 `Seq`、来源 Gate 和会话回包。`Person` 回显保持消息类型与内容，但经过重新编码，不保证请求与响应的原始字节相同。

处理函数同步运行在 Game 的业务循环中，不应长时间阻塞。返回 `nil, nil` 表示不回复；未知或未绑定的消息、非法响应以及处理错误不会产生客户端错误回包。M4 不引入 SDK、RPC、玩家会话或鉴权。

运行 `./scripts/gen-proto-go.sh` 生成协议代码后，可用 `go test ./src/service_game ./src/game/demo` 验证注册、回包与业务内容。本地保留 `src/run/m1_e2e_test.go` 和 `src/run/m5_e2e_test.go` 时，可用 `GOGAMESERVER_M1_E2E=1 go test ./src/run -run '^(TestM4CLI|TestM5CLI)$' -count=1 -v` 运行真实进程验收；这两个验收文件不随仓库分发。

需要鉴权、会话或定向推送的业务可参考 [M5 双人房间示例](../src/game/demo/rooms.go) 使用玩家会话 API。

## Gate 路由与转发失败

Gate 从 etcd 的本地发现目录选择 `[gamegate].target` 指定的 Game；未配置时要求目录中只有一个 Game。目录失去同步后暂停给新连接分配，已有路由仍可用，只要原 Game 在 Proxy 上可达。请求一旦排入发往某个 Game 的队列，该 TCP 连接后续请求和断线通知都发往同一实例；不会因租约过期或失败自动改投。客户端重连后的跨实例归属不在首版范围内。

转发请求带 Gate 分配的 `RequestId`、客户端 `Seq` 和 5 秒准入截止时间（Unix 毫秒，依赖服务时钟一致）。Game 普通回复带回 `RequestId`；主动推送为零。Proxy 根据握手连接表判定可达性；Proxy 或 Game 在处理开始前明确拒绝时，Gate 用原 `Seq` 回复 `Rejection`（4102）。可能的路由错误码是 `game_unavailable`、`game_overloaded` 和 `game_deadline_exceeded`。

Gate 发送队列耗尽仍会关闭来源客户端。框架不自动重试；显式路由拒绝表示请求未开始执行，链路中断或客户端等不到回复则无法判定请求是否已执行。此类未知结果下只重试具备幂等语义的操作。准入截止时间不会取消已执行的 handler。
