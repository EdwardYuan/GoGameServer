# 接入 Game 客户端业务

在启动 Game 前，先通过 `protocol.RegisterType` 注册业务 protobuf 类型与协议号，再用 `GameServer.RegisterClientHandler` 将该协议号绑定到当前 Game 实例的处理函数。CLI 的组装示例见 `src/run/run.go`；`src/game/demo` 注册了 `Person`（4002）回显和 `AddressBook`（4001）联系人列表。后者只返回原顺序的姓名与 ID，不访问持久化数据。

处理函数接收已解码的 protobuf 消息，返回任意已注册的 protobuf 类型作为响应。Game 根据响应类型写入 `MsgID`，按原请求的 `Seq`、来源 Gate 和会话回包。`Person` 回显保持消息类型与内容，但经过重新编码，不保证请求与响应的原始字节相同。

处理函数同步运行在 Game 的业务循环中，不应长时间阻塞。返回 `nil, nil` 表示不回复；未知或未绑定的消息、非法响应以及处理错误不会产生客户端错误回包。M4 不引入 SDK、RPC、玩家会话或鉴权。

仓库内的注册、回包与业务内容测试可用 `go test ./src/service_game ./src/game/demo` 运行。若工作区保留了包含 `TestM4CLI` 的本地进程测试文件（`src/run/m1_e2e_test.go` 被 Git 忽略），可用 `GOGAMESERVER_M1_E2E=1 go test ./src/run -run '^TestM4CLI$' -count=1 -v` 验证同一 TCP 连接上的两种业务往返。
