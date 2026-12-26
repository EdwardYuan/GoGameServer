# 本地部署

使用 Linux、Bash 4+、util-linux 的 `flock`、Go 1.26+、`protoc`、`protoc-gen-go`，以及同版本的 etcd v3 和 `etcdctl`。将工具所在目录加入 `PATH`。完整玩法示例不需要启动 RabbitMQ、Redis 或 MySQL。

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

手动运行时仍可使用 `./scripts/build.sh` 和原示例 `bin/config/config.toml`。各角色共用 `GoGameServer --config <配置路径> --cpuprofile= run <角色> <实例编号>`，DB 相对路径以 DB 进程工作目录为准。
