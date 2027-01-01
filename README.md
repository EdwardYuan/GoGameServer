# GoGameServer

[![License: MITNC-1.1](https://img.shields.io/badge/License-MITNC--1.1-red.svg)](https://github.com/the-shop/mitnc/blob/v1.1/LICENSE)

GoGameServer 是一个用 Go 编写的消息驱动游戏服务端。客户端通过 TCP 连接 Gate，内部消息由 Proxy 在各服务之间转发。仓库包含登录、昵称存档和双人房间示例，可作为接入自定义玩法的起点。

## 运行架构

```mermaid
flowchart LR
    Client["客户端"] <-->|TCP| Gate
    Gate <--> Proxy
    Proxy <--> Game
    Proxy <--> Login
    Proxy <--> DB
    DB <--> MySQL
```

| 服务 | 职责 |
| --- | --- |
| Gate | 接收客户端 TCP 帧，从服务目录选择 Game，后续请求和断线通知发往同一 Game。 |
| Proxy | 根据已握手的连接和目标实例转发内部消息。Game 通过它调用 Login 和 DB。 |
| Game | 在单个业务循环中处理玩家会话、客户端消息和房间状态。 |
| Login | 校验登录凭证并签发 Ed25519 票据，由 Game 验签。 |
| DB（`dbserver`） | 使用 MySQL 执行玩家存档和已注册的领域存储操作。旧配置的处理方式见 [MySQL 存档](docs/local-deployment.md#mysql-存档)。 |

etcd 负责服务实例的租约注册、发现和玩家归属，不转发业务消息。五个角色由同一个二进制通过 `run <角色> <实例编号>` 分别启动；MySQL schema 由 `migrate` 子命令管理。详见[架构说明](docs/architecture.md)。

## 构建与测试

需要 Go 1.26+ 和 `protoc`。安装 `protoc-gen-go` 并将其安装目录加入 `PATH`（默认是 `$(go env GOPATH)/bin`，设置了 `GOBIN` 时使用该目录）：

```sh
go install google.golang.org/protobuf/cmd/protoc-gen-go@v1.36.12
gobin="$(go env GOBIN)"
export PATH="${gobin:-$(go env GOPATH)/bin}:$PATH"
./scripts/build.sh
```

构建脚本会生成本地 Protobuf Go 文件，并输出 `bin/GoGameServer`。如果只运行测试：

```sh
./scripts/gen-proto-go.sh
go test ./...
```

## 本地启动

在 Linux 上，除了构建工具，还需要 Bash 4+、`flock`、同版本的 etcd v3 和 `etcdctl`，以及已启动的 MySQL 8.4。先创建开发数据库并导出 `GGS_MYSQL_DSN`，格式及权限见 [MySQL 存档](docs/local-deployment.md#mysql-存档)。

```sh
./scripts/local-stack.sh start
./scripts/local-stack.sh credentials
```

`start` 会构建程序、执行数据库迁移，并启动 etcd 和五个服务。Gate 默认在 `127.0.0.1:8890` 接收 TCP 连接。可用 `credentials` 输出的 `alice`、`bob` 测试令牌发送 `Login`，随后用 `SetName` 保存昵称，或让两位玩家用 `JoinRoom` 加入同一房间。

停止环境：`./scripts/local-stack.sh stop`。配置、探针和排障见[本地部署](docs/local-deployment.md)。

## 开发入口

| 路径 | 用途 |
| --- | --- |
| [`src/cmd/`](src/cmd/) · [`src/run/`](src/run/) | CLI、服务组装和生命周期管理。 |
| [`src/protocol/`](src/protocol/) · [`src/codec/`](src/codec/) · [`proto/`](proto/) | 客户端帧、内部服务帧和内部 Protobuf 定义。 |
| [`src/service_common/`](src/service_common/) | 服务注册与发现、Proxy 连接、玩家归属等共享设施。 |
| [`src/service_game/`](src/service_game/) | Game 消息处理器注册、玩家会话和业务 RPC。 |
| [`src/service_login/`](src/service_login/) | 通用登录认证和 AMQP LoginGate。 |
| [`src/service_db/`](src/service_db/) | 存档后端、MySQL 迁移和领域存储操作注册。 |
| [`src/game/demo/`](src/game/demo/) | 历史包名；默认 Game 入口仍从这里注册联系人回显和地址簿处理器。 |
| [`examples/rooms/`](examples/rooms/) · [`examples/text/`](examples/text/) | 双人房间验证和文本 RPC 示例，由 [`examples/main.go`](examples/main.go) 组装。 |

默认框架入口 `src/main` 不依赖 `examples/`。本地示例栈使用 `examples/main.go`，在同一套框架服务上启用房间和文本示例。

新增玩法时，先注册客户端 Protobuf 消息号，再在 Game 中注册对应 handler。需要持久化的领域操作在 DB 中注册，由 Game 经 Proxy 调用。完整步骤见[游戏开发指南](docs/game-development-guide.md)。

## 许可证

本项目采用 [MITNC-1.1](LICENSE)，属于源码可用许可（非 OSI 开源许可）。

## 致谢

本项目曾使用 JetBrains 提供的免费开源许可证在 GoLand 中开发。

<a href="https://www.jetbrains.com/?from=gnet" target="_blank"><img src="https://resources.jetbrains.com/storage/products/company/brand/logos/jb_beam.png" width="250" align="middle"/></a>
