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

## 独立 Login 认证（M6.2）

旧配置没有 `[auth]` 时沿用注入的验证器，示例配置显式使用 `mode="demo"`。Demo 接受固定凭证 `local-alice`、`local-bob`，仅用于本机测试。启用真实认证后即使 Login 故障也不会回退到 Demo。

1. 在私有终端运行 `go run ./scripts/login-example`，一次生成两份客户端令牌、一对 Ed25519 密钥和对应配置。输出包含秘密，勿提交或写入共享日志。
2. 用输出的 `[auth]` 替换 Game 配置中的对应段。默认目录中须有唯一 Login，可用 `target="login_8"` 指定实例。Game 只需要公钥。
3. 启动 etcd、Proxy。仅在 Login 进程的环境中设置并导出 `GGS_LOGIN_SEED` 和 `GGS_LOGIN_ACCOUNTS`，然后运行 `GoGameServer run login 8`。再启动 Game、Gate。各服务使用同一 etcd 和 Proxy。旧 RabbitMQ 示例仍保留，CLI 的 `login` 已改用新服务。
4. 客户端仍发 `Login`（4100），将对应的明文令牌填入 `credential`，使用非零 `Seq`。收到 `LoginResult`（4101）后再发受保护请求。断线重连或接管时重新认证。

Login 在启动时读取 32 字节十六进制种子，以及 JSON 格式的 `玩家 ID → SHA-256(令牌原文) 的十六进制摘要`。令牌需为高熵随机字符串（32–512 字节），不接受人类密码作为配置方案。修改账号配置需重启 Login；已建立的 Game 会话按原生命周期保留。当前 TCP 链路未加密，服务握手也没有强身份认证，仅限受信任的隔离环境。

Game 经 Proxy 发起认证。Login 返回内部签名票据，有效期 10 秒，绑定 Game 名和本次随机数；拒绝结果同样签名。Game 验证签名、目标、随机数和有效期后提交。每个 Game 最多并发 64 次认证，单次限时 2 秒。断线或被接管的连接无法再通过迟到的认证结果绑定会话。自定义 `VerifyIdentity` 必须支持并发和上下文取消，凭证无效时返回 `service_game.ErrInvalidCredentials`。

客户端拒绝码（4102）：`invalid_credentials` 表示凭证无效；`login_pending` 表示当前连接已有认证在处理；`auth_timeout` 表示超时；`auth_unavailable` 包括发现不可用、服务过载、票据无效等情况。
