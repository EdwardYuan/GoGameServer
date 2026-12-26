# 本地部署

使用 Linux、Bash 4+、util-linux 的 `flock`、Go 1.26+、`protoc`、`protoc-gen-go`，以及同版本的 etcd v3 和 `etcdctl`。将工具所在目录加入 `PATH`。本地脚本显式选择 bbolt，完整玩法示例不需要启动 RabbitMQ、Redis 或 MySQL。

```sh
go install google.golang.org/protobuf/cmd/protoc-gen-go@v1.36.12
export PATH="$(go env GOPATH)/bin:$PATH" # 设置了 GOBIN 时改用该目录
./scripts/local-stack.sh start
./scripts/local-stack.sh credentials
```

`start` 自动生成 protobuf、构建服务并启动 etcd → Proxy → Login → DB → Game → Gate。脚本通过 `etcdctl` 检查 etcd，其他服务等待各自的启动成功日志。Gate 在 `127.0.0.1:8890` 接收 TCP 客户端。使用 `credentials` 显示的 `alice`、`bob` 令牌发送 `Login`，成功后可用 `SetName` 保存昵称，或让两人用 `JoinRoom` 加入同一房间。协议见 [客户端与游戏处理器](game-handlers.md)。

| 命令 | 行为 |
| --- | --- |
| `./scripts/local-stack.sh build` | 生成 protobuf 并构建本地二进制 |
| `./scripts/local-stack.sh start` | 构建并启动完整环境；已有受管进程时拒绝重复启动 |
| `./scripts/local-stack.sh stop` | 从 Gate 开始逆序发送 SIGTERM，等待退出 |
| `./scripts/local-stack.sh restart` | 先停止，再重新构建并启动 |

运行目录默认是仓库下的 `.local-stack/`。可设置 `GGS_LOCAL_DIR` 为独立、私有的目录；之后的管理命令应使用同一个目录。目录中包含统一的 `config.toml`、`logs/<服务>.log`、本地测试凭证 `credentials.local`、etcd 数据和 `players.db`。构建生成的内容和运行数据不入库。停止、重启会保留凭证和数据库；已确认的昵称仍可读取，房间和会话会重新建立。各服务日志在下次启动对应进程时覆盖。

所有监听地址均为 IPv4 回环地址。端口可在 `start` 或 `restart` 时通过下列环境变量覆盖；同一个运行目录建议始终使用相同端口，尤其是 etcd peer 端口。

| 环境变量 | 默认端口 |
| --- | --- |
| `GGS_ETCD_PORT` | 2359 |
| `GGS_ETCD_PEER_PORT` | 2360 |
| `GGS_PROXY_PORT` | 9100 |
| `GGS_GATE_PORT` | 8890 |

服务启动失败时，脚本会回收已启动的进程，并输出对应日志路径。如果停止超时，进程记录会被保留，可以根据日志排查后再次运行 `stop`。脚本生成的令牌和签名密钥仅供本机测试；当前 TCP 未启用 TLS。

手动运行时仍可使用 `./scripts/build.sh` 和示例 `bin/config/config.toml`。各角色共用 `GoGameServer --config <配置路径> --cpuprofile= run <角色> <实例编号>`。手动使用 bbolt 时须显式设置 `[dbserver].backend = "bbolt"` 和 `[dbserver].path = "players.db"`；相对路径以 DB 进程工作目录为准。

## MySQL 存档

`dbserver` 默认使用 MySQL 8.4，`[dbserver].backend` 可省略或设为 `"mysql"`。Game 启用 `[storage].mode = "db"`，并按需设定 `[storage].target = "dbserver_1"`。

先创建空数据库，再用部署环境提供 `GGS_MYSQL_DSN`，格式为 Go MySQL 驱动 DSN，例如 `用户:密码@tcp(主机:3306)/库名?tls=true`。迁移进程应使用有建表、写入版本记录和校验 schema 权限的账号；运行中的 `dbserver` 仅需要读取 `schema_version`，以及读写 `player_profiles`（`SELECT`、`INSERT`、`UPDATE`）。

```sh
./scripts/build.sh
./bin/GoGameServer migrate
./bin/GoGameServer --config bin/config/config.toml --cpuprofile= run dbserver 1
```

迁移与启动分别在各自注入 DSN 的环境运行，启动 DB 前先启动 etcd 和 Proxy。`migrate` 使用内置迁移，当前版本已就绪时可重复执行；每个库由部署流程单独执行迁移。MySQL 的多条 DDL 不在同一事务内，迁移中断后应检查残留表和版本记录再恢复。`dbserver` 在连接及 schema 检查通过前不会连接 Proxy 或注册 etcd；失败时退出，不回退到 bbolt。

默认连接池最多 8 个连接、保留最多 4 个空闲连接，连接最长使用 5 分钟。启动检查限时 5 秒；DSN 的 `timeout`、`readTimeout`、`writeTimeout` 默认也为 5 秒，可在 DSN 中覆盖。

本地存储集成测试：给测试专用 MySQL 实例设置 `GOGAMESERVER_TEST_MYSQL_DSN`，执行 `go test ./src/service_db -run '^TestMySQLStore$' -count=1`。测试账号需要创建和删除临时库、建表及创建触发器的权限。Go CI 使用 MySQL 8.4 服务容器运行相同测试。

### 完整进程验收

在 Linux 上将 `etcd` v3 加入 `PATH`，并为专用 MySQL 8.4 实例设置 `GOGAMESERVER_TEST_MYSQL_DSN`。测试账号需能创建和删除临时库、执行迁移及重命名临时库内的表。验收自行选择本地端口、创建并清理独立数据库，使用独立 Login 签发认证票据。

```sh
./scripts/gen-proto-go.sh
GOGAMESERVER_MYSQL_E2E=1 go test -race ./src/run -run '^TestMySQLPersistenceE2E$' -count=1 -v
```

验收通过 Gate 的 TCP 客户端执行登录、读档、改名和重连，重启 Game、DB 后复用原 MySQL 库。测试还检查表暂时不可用时的错误与恢复，以及领域操作的类型化结果、调用权限和未注册操作拒绝。测试处理器仅在验收进程中注册；Go CI 会运行此验收。

## 存活、就绪与停机

本地部署可用 `GGS_HEALTH_BASE_PORT=9201 ./scripts/local-stack.sh start` 开启 HTTP 探针。Proxy、Login、DB、Game、Gate 依次使用回环端口 9201–9205。手动启动时，为每个实例指定独立的 `--health-addr 127.0.0.1:<端口>`；默认关闭。探针不需要凭证，建议绑定回环或管理网络。

```sh
curl -i http://127.0.0.1:9205/livez
curl -i http://127.0.0.1:9205/readyz
```

- `GET /livez`：HTTP 探针仍可响应时返回 200。依赖中断或停机摘流期间也可以存活。
- `GET /readyz`：启动未完成、停机中，或当前依赖条件不满足时返回 503。各服务要求有效的 etcd 租约确认；Proxy 和 Gate 要求本地监听器运行；Gate、Game、Login 和 DB 还要求 Proxy 握手连接有效。Gate 要求当前目录能选出目标 Game；Game 要求已启用的 Login、DB 目标在当前目录中。目录候选并不证明目标当前可达，单次请求仍以 Proxy 的路由结果为准。

`SIGTERM` 或 `SIGINT` 触发摘流：就绪立即变为 503，服务停止受理新业务并撤销 etcd 注册。仅探针状态变化不会中断现有玩法，例如发现过期时，已绑定的 Gate 连接仍可继续访问可达的 Game。

按 Gate → Game → DB/Login → Proxy → etcd 停止。Gate 拒绝新连接，向已有连接的新请求返回 `game_unavailable`，给先前已转发请求保留约 2.25 秒回复窗口。Game 取消未完成的登录、拒绝未进入业务处理的请求，并继续收集已受理的存档结果。DB 停止接收新请求并撤销注册，等待已受理的请求排空；撤销注册后若再等 3 秒仍未排空，则取消存储工作。工作协程退出后，DB 尝试刷新回复并关闭存储后端。Login 完成已入队认证。回复写出是尽力而为，连接断开时仍应按 [存档协议](game-handlers.md#玩家存档m63) 核对未确认写入。

## etcd TLS 与访问控制

手动部署时，将 `[etcd].endpoints` 设为 `https://<etcd 主机>:2379`。注册和发现都会校验证书及主机名，最低支持 TLS 1.2。默认使用系统信任库；使用私有 CA 时，在服务进程设置 `GGS_ETCD_CA_FILE`，指向 CA 的 PEM 文件。

在 etcd 端启用认证，为每个实例创建独立账号，并在该实例的进程环境中同时设置 `GGS_ETCD_USERNAME` 和 `GGS_ETCD_PASSWORD`。未启用 TLS 的 endpoint 会拒绝这些配置。不要在应用进程中使用 etcd 管理员账号。

使用 etcd 管理员身份分配权限。例如，`game_1` 需要读写自己的注册键，并读取 `services/` 前缀来发现 Login 和 DB；可在创建 `ggs-game-1` 角色和对应用户后执行：

```sh
etcdctl role grant-permission ggs-game-1 readwrite services/game_1
etcdctl role grant-permission ggs-game-1 read services/ --prefix
etcdctl user grant-role game_1 ggs-game-1
```

Gate 同样需要自己的注册键和前缀读取权限；Proxy、Login、DB 只需要读写各自的注册键。默认本地脚本保留无需凭证的回环 etcd，供开发和回归使用。

Game 还需要读写共享的玩家归属前缀，其他角色不需要：

```sh
etcdctl role grant-permission ggs-game-1 readwrite player-owners/ --prefix
```

同一部署的所有 Game 必须使用同一套 etcd 数据，并使用不同的实例编号。玩家归属不会随租约过期清除，迁移或备份时应保留 `player-owners/`。部署全局归属时，先停止旧版 Game，再启动已包含归属检查的实例；不能混用仍可绕过检查的旧版本。

## Proxy 内部链路 mTLS

在 Proxy、Gate、Game、Login 和 DB 进程分别设置 `GGS_PROXY_TLS=mtls`、`GGS_PROXY_TLS_CA_FILE`、`GGS_PROXY_TLS_CERT_FILE` 和 `GGS_PROXY_TLS_KEY_FILE`。文件使用 PEM 格式。为内部链路使用专用 CA，为每个实例签发独立证书和私钥：

| 进程 | 证书要求 |
| --- | --- |
| Proxy | `serverAuth`；DNS 或 IP SAN 必须匹配 `[proxy].addr` 的主机部分。 |
| Gate、Game、Login、DB | `clientAuth`；唯一的 URI SAN 必须是 `spiffe://gogameserver/service/<实例名>`，如 `spiffe://gogameserver/service/game_1`。 |

Proxy 验证客户端证书后，还会核对 URI SAN 与应用握手声明的实例名。每个内部端口只使用一种传输模式；启用 mTLS 后，不接受明文握手。证书配置不完整时服务启动失败，更新证书后需重启对应进程。开发环境未设置这些变量时继续使用原有回环 TCP。此设置不影响客户端到 Gate 的 TCP 协议和 HTTP 探针。
