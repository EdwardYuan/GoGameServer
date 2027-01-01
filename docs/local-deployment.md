# 本地部署

使用 Linux、Bash 4+、util-linux 的 `flock`、Go 1.26+、`protoc`、`protoc-gen-go`，以及同版本的 etcd v3 和 `etcdctl`。将工具所在目录加入 `PATH`。本地脚本使用已启动的 MySQL 8.4，不需要 RabbitMQ 或 Redis。

首次启动前运行[本地 MySQL 初始化](#本地-mysql-初始化)，并导出运行和迁移 DSN。`start` 和 `restart` 都会在启动服务前执行 schema 迁移；如果已有开发库，仍可直接提供 DSN。未设置 `GGS_MYSQL_MIGRATION_DSN` 时，迁移使用 `GGS_MYSQL_DSN`。两套 DSN 必须指向相同的 MySQL 网络协议、地址、端口（如适用）和数据库。本地脚本会在执行 DDL 前校验目标，不一致时终止迁移。

```sh
go install google.golang.org/protobuf/cmd/protoc-gen-go@v1.36.12
export PATH="$(go env GOPATH)/bin:$PATH" # 设置了 GOBIN 时改用该目录
./scripts/local-stack.sh start
./scripts/local-stack.sh credentials
```

`start` 自动生成 protobuf、构建服务并启动 etcd → Proxy → Login → DB → Game → Gate。脚本通过 `etcdctl` 检查 etcd，其他服务等待各自的启动成功日志。Gate 在 `127.0.0.1:8890` 接收 TCP 客户端。使用 `credentials` 显示的 `alice`、`bob` 令牌发送 `Login`，成功后可用 `SetName` 保存昵称，或让两人用 `JoinRoom` 加入同一房间。

| 命令 | 行为 |
| --- | --- |
| `./scripts/local-stack.sh build` | 生成 protobuf 并构建本地二进制 |
| `./scripts/local-stack.sh start` | 构建并启动完整环境；已有受管进程时拒绝重复启动 |
| `./scripts/local-stack.sh stop` | 从 Gate 开始逆序发送 SIGTERM，等待退出 |
| `./scripts/local-stack.sh restart` | 先停止，再重新构建并启动 |

运行目录默认是仓库下的 `.local-stack/`。可设置 `GGS_LOCAL_DIR` 为独立、私有的目录；之后的管理命令应使用同一个目录。目录中包含统一的 `config.toml`、`logs/<服务>.log`、迁移日志 `logs/migrate.log`、本地测试凭证 `credentials.local` 和 etcd 数据。玩家存档保存在 MySQL；复用同一数据库重启后，仍可读取已确认的昵称，房间和会话会重新建立。各日志在下次执行对应进程时覆盖。

所有监听地址均为 IPv4 回环地址。端口可在 `start` 或 `restart` 时通过下列环境变量覆盖；同一个运行目录建议始终使用相同端口，尤其是 etcd peer 端口。

| 环境变量 | 默认端口 |
| --- | --- |
| `GGS_ETCD_PORT` | 2359 |
| `GGS_ETCD_PEER_PORT` | 2360 |
| `GGS_PROXY_PORT` | 9100 |
| `GGS_GATE_PORT` | 8890 |

服务启动失败时，脚本会回收已启动的进程，并输出对应日志路径。如果停止超时，进程记录会被保留，可以根据日志排查后再次运行 `stop`。脚本生成的令牌和签名密钥仅供本机测试；当前 TCP 未启用 TLS。

手动运行房间或文本示例时使用 `./scripts/build.sh ./bin/GoGameServer ./examples` 和示例 `bin/config/config.toml`。直接运行 `./scripts/build.sh` 构建的是框架入口。各角色共用 `GoGameServer --config <配置路径> --cpuprofile= run <角色> <实例编号>`。无存档示例使用 `[storage].mode = "off"`，无需启动 `dbserver` 或 MySQL。

## MySQL 存档

`dbserver` 使用 MySQL 8.4。Game 启用 `[storage].mode = "db"`，并按需设定 `[storage].target = "dbserver_1"`。

### 本地 MySQL 初始化

在已启动、可通过 `127.0.0.1` 访问的 MySQL 8.4 实例上，使用 `mysql_config_editor` 为管理员配置登录路径。管理员需能创建库、创建账号和授权。先导出 `GGS_LOCAL_MYSQL_MIGRATION_PASSWORD` 和 `GGS_LOCAL_MYSQL_RUNTIME_PASSWORD`，使用两个不同的开发密码（16–64 位字母、数字或下划线）。

```sh
mysql_config_editor set --login-path=ggs-local-admin --user=root --password
./scripts/build.sh
./scripts/init-local-mysql.sh

database="${GGS_LOCAL_MYSQL_DATABASE:-ggs_dev}"
target="tcp(127.0.0.1:${GGS_LOCAL_MYSQL_PORT:-3306})/$database"
export GGS_MYSQL_MIGRATION_DSN="${database}_migrate:${GGS_LOCAL_MYSQL_MIGRATION_PASSWORD}@$target"
export GGS_MYSQL_DSN="${database}_run:${GGS_LOCAL_MYSQL_RUNTIME_PASSWORD}@$target"
```

脚本创建开发库和两个仅限回环访问的专用账号，再调用 `GoGameServer migrate`，最后给运行账号授予表级权限。初始化可用同一组参数重复执行；已有账号的密码不会被修改，轮换须由管理员显式完成。可通过 `GGS_LOCAL_MYSQL_DATABASE` 和 `GGS_LOCAL_MYSQL_PORT` 覆盖默认库名 `ggs_dev` 和端口 `3306`。

### 生产部署与手动迁移

生产由部署流程预建库、创建专用账号并注入凭证。顺序为预建库和迁移授权 → 执行 `migrate` → 运行授权 → 启动 DB 并等待就绪 → 接入流量。迁移账号需要 `player_profiles` 和 `schema_version` 的 `CREATE`、`SELECT`，另需 `schema_version` 的 `INSERT`。运行账号只需 `schema_version` 的 `SELECT`，以及 `player_profiles` 的 `SELECT`、`INSERT`、`UPDATE`。

可在仓库外创建权限为 `0600` 的 `mysql-migrate.env`，填入 Go MySQL 驱动格式的 DSN（生产按部署配置启用 TLS）：

```dotenv
GGS_MYSQL_DSN=migrator:password@tcp(127.0.0.1:3306)/ggs
GGS_MYSQL_EXPECTED_DSN=runtime:password@tcp(127.0.0.1:3306)/ggs
```

```sh
./scripts/build.sh
./bin/GoGameServer migrate --env-file /path/to/mysql-migrate.env
```

文件使用 `KEY=VALUE` 格式，支持空行和以 `#` 开头的整行注释。DSN 写在 `=` 后，按原样读取；不加引号，也不使用 `export` 或变量展开。指定 `--env-file` 时，不需要提前导出变量，迁移也不会回退到进程环境。不指定该选项时，`migrate` 仍从进程环境读取这两个变量。

`GGS_MYSQL_DSN` 必填，用于实际连接和建表。`GGS_MYSQL_EXPECTED_DSN` 可省略；使用独立迁移账号时建议填写运行账号的 DSN，它只用于核对目标。本地脚本会自动设置这个变量。两套 DSN 的目标以驱动补全默认值后的协议、地址（含端口）和数据库名为准，不解析主机名别名。

迁移成功后，先启动 etcd 和 Proxy，再在已注入**运行账号** `GGS_MYSQL_DSN` 的环境中启动 `dbserver`：

```sh
./bin/GoGameServer --config bin/config/config.toml --cpuprofile= run dbserver 1
```

MySQL 是唯一的存档后端。旧配置应移除 `[dbserver]` 下的 `backend` 和 `path`；已有的 `backend = "mysql"` 可以保留。其他 `backend` 值或非空 `path` 会使 DB 启动失败。已有 MySQL 存档无需转换；遗留的 bbolt 文件 `players.db` 不会自动导入或删除。

当前框架 schema 为 v2，支持从 v1 升级，保留已有存档。DB 启动要求版本精确匹配。默认先摘流并排空旧 DB，再迁移和启动新版；若要滚动发布，须事先验证旧进程继续运行、重启和回滚在过渡期的兼容性。`dbserver` 在连接及 schema 检查通过前不会连接 Proxy 或注册 etcd；失败时退出。

从 v1 升级时，迁移账号还需 `schema_version` 的 `UPDATE`、两个新表的 `CREATE` 和 `SELECT`，以及 `partition_write_authority` 的 `REFERENCES`。运行账号对两个新表只需 `SELECT`。授权初始化用单独的运维账号执行；本地初始化脚本会更新迁移和运行账号的权限。

同一数据库上的迁移命令会串行执行，等待锁计入 30 秒超时。MySQL 多条 DDL 不在同一事务内，恢复步骤如下：

1. 保持流量关闭，确认指向正确实例，备份当前数据库。用 `SELECT version FROM schema_version WHERE id = 1` 检查版本（表或记录可能尚不存在），对照 `src/service_db/migrations/` 下的 SQL，用 `SHOW CREATE TABLE` 核对已存在的表和约束。
2. 若表定义一致，只缺少后续表或版本记录，用原迁移账号再次执行 `GoGameServer migrate`。建表可重放，每一步都在检查表后才记录版本。若定义不一致，先按备份和迁移文件修复或恢复到已知版本，再重试；不要通过手改版本记录跳过迁移。
3. 确认迁移成功、版本为 2，使用运行账号启动 DB，等待就绪后恢复流量。

默认连接池最多 8 个连接、保留最多 4 个空闲连接，连接最长使用 5 分钟。启动检查限时 5 秒；DSN 的 `timeout`、`readTimeout`、`writeTimeout` 默认也为 5 秒，可在 DSN 中覆盖。

本地存储和迁移集成测试：给测试专用 MySQL 实例设置 `GOGAMESERVER_TEST_MYSQL_DSN`，执行 `go test -race ./src/service_db -run '^(TestMySQLStore|TestMySQLMigration)$' -count=1`。测试账号需要创建和删除临时库、建表及创建触发器的权限。Go CI 使用 MySQL 8.4 服务容器运行相同测试。

完整的 Gate → Proxy → Game → DB/MySQL 真实进程自动验收仍是发布门槛；当前测试覆盖 MySQL 迁移和存档。

### 首次初始化分区写入授权（5.1）

v2 迁移只创建表。强制写入校验按下文配置；生产跨实例接管须通过阶段 5.4 验收。etcd 继续服务登录路由；DB 的授权检查只使用 MySQL。

1. 保持客户端流量关闭，升级 Proxy、Game、Gate 和 DB。使用 Proxy mTLS，按实例发放证书。记录分区当前 Game 启动日志中的实例名与 32 位十六进制进程标识。同一进程重连 Proxy 保持标识，同名 Game 重启会生成新标识。明文链路可继续用于原有本地流程，但不能通过授权检查。
2. 在归属稳定时，从受信的 etcd `player-owners/` 记录导出玩家与分区映射：key 后缀是无填充的 Base64 URL 编码玩家 ID，value 是逻辑分区。用稳定玩家 ID 与 MySQL 现有存档逐一核对。对缺失、冲突或无效的归属，先用受信业务记录核实并补齐；不要用请求自报分区或当前散列重新推算旧玩家。领域资源由游戏从受信业务登记初始化，后续须在业务事务中核验。
3. 用运维账号按分区事务初始化，先插入授权记录，再导入该分区的绑定。以下是参数化 SQL 示例（`?` 表示运维工具绑定的参数）：

   ```sql
   START TRANSACTION;
   INSERT INTO partition_write_authority
       (partition_id, generation, game_instance, process_id, operation_id)
       VALUES (?, 1, ?, UNHEX(?), ?);
   INSERT INTO player_partition_bindings (player_id, partition_id) VALUES (?, ?);
   COMMIT;
   ```

   给每次初始化分配独立操作 ID。批量导入须在提交前检查错误，失败时回滚。重跑前核对已有行：完全一致可视为已初始化；冲突则停止调查，不覆盖记录、不重置代次。后续更换写入者（包括同名重启）须通过交接命令推进到更高代次。
4. 检查现有存档没有缺失绑定，例如使用 `player_profiles LEFT JOIN player_partition_bindings USING (player_id)`，筛选绑定表 `player_id IS NULL`。游戏集成可在 Game 循环外调用 `CheckPlayerWriteAuthority`，传入玩家和预期代次，其分区来自 Game 本地配置。未绑定的新玩家检查结果为拒绝，须先完成受信绑定。检查结果只反映查询时刻，不能作为后续事务的写入许可。

Proxy 在 mTLS 握手时校验证书实例名，并把 Game 启动标识绑定到该连接。转发到 DB 时，Proxy 覆盖来源实例名和进程标识；Gate 和客户端不传递授权身份。此机制依赖受信服务进程及其实例证书，不能隔离已控制同名服务凭证和进程的攻击者。

### 强制事务内写入授权（5.2）

- 在流量关闭期间，为 Game 设置 `GGS_GAME_WRITE_GENERATION`（当前授权的正整数代次）；Game 将本地分区和代次附在存档写入及领域操作请求中。根据当前启动日志初始化进程授权，确认授权和玩家绑定后再接流。重启不能继续使用旧进程的授权。
- 为能访问同一 MySQL 数据的所有 DB 实例设置 `GGS_MYSQL_REQUIRE_WRITE_AUTHORITY=1`。这是按 DB 进程启用的开关，覆盖其所有分区；缺少玩家绑定、代次或可信进程身份的写入一律拒绝。此模式要求 MySQL，且存在旧式领域操作注册时，DB 启动会失败。未启用时保留旧部署兼容路径；不要让该路径与受保护分区共用同一写入目标。
- 领域操作使用 `RegisterGuardedStorageOperation`。在游戏自己开启的、指向同一权威 MySQL 库的事务内，先调用 `WriteAuthority.LockPlayer` 或 `LockResource`，再验证业务、处理幂等和变更。`LockResource` 的回调必须在该事务内从可信记录读取所属分区，锁定可变绑定直到提交。任何校验错误都应回滚；业务明确拒绝可返回 `game.ErrConflict`，提交失败或无法确认仍按结果未知处理。框架不会自动重放副作用操作。
- 锁顺序为**分区授权行 → 玩家或领域归属记录 → 业务数据及幂等记录**。写入持有授权行共享锁到事务结束；推进代次在同一授权行取得排他锁。每次操作应只写一个已验证的分区；涉及多个资源时应按固定顺序验证并锁定其归属，不能只核验其中一个资源。
- 当前仓库的玩家改名写入统一经过 DB worker，正常请求、排队请求和停机排空使用同一写入路径；停机没有额外的独立持久化写入。上线前还须审计游戏自己的领域操作、后台任务、刷盘和直连 SQL 客户端。存在任何绕过事务校验的必要写入，就不能对该分区启用接管。
- 授权拒绝通过 `service_game.ErrStorageWriteAuthorityLost` 返回，客户端玩家存档收到 `storage_write_authority_lost`；业务冲突与 `ErrStorageResultUnknown` 独立。授权拒绝不能靠重试旧代次恢复，结果未知应按业务幂等键重试或查询。

## 存活、就绪与停机

本地部署可用 `GGS_HEALTH_BASE_PORT=9201 ./scripts/local-stack.sh start` 开启 HTTP 探针。Proxy、Login、DB、Game、Gate 依次使用回环端口 9201–9205。手动启动时，为每个实例指定独立的 `--health-addr 127.0.0.1:<端口>`；默认关闭。探针不需要凭证，建议绑定回环或管理网络。

```sh
curl -i http://127.0.0.1:9205/livez
curl -i http://127.0.0.1:9205/readyz
```

- `GET /livez`：HTTP 探针仍可响应时返回 200。依赖中断或停机摘流期间也可以存活。
- `GET /readyz`：启动未完成、停机中，或当前依赖条件不满足时返回 503。各服务要求有效的 etcd 租约确认；Proxy 和 Gate 要求本地监听器运行；Gate、Game、Login 和 DB 还要求 Proxy 握手连接有效。Gate 要求当前目录能选出目标 Game；Game 要求已启用的 Login、DB 目标在当前目录中。目录候选并不证明目标当前可达，单次请求仍以 Proxy 的路由结果为准。

`SIGTERM` 或 `SIGINT` 触发摘流：就绪立即变为 503，服务停止受理新业务并撤销 etcd 注册。仅探针状态变化不会中断现有玩法，例如发现过期时，已绑定的 Gate 连接仍可继续访问可达的 Game。

按 Gate → Game → DB/Login → Proxy → etcd 停止。Gate 拒绝新连接，向已有连接的新请求返回 `game_unavailable`，给先前已转发请求保留约 2.25 秒回复窗口。Game 取消未完成的登录、拒绝未进入业务处理的请求，并继续收集已受理的存档结果。DB 停止接收新请求并撤销注册，等待已受理的请求排空；撤销注册后若再等 3 秒仍未排空，则取消存储工作。工作协程退出后，DB 尝试刷新回复并关闭存储后端。Login 完成已入队认证。

## 容量与过载

- Gate 沿用连接和单连接发送缓冲上限，Proxy 发送队列有 64 个位置。发送队列满时向当前请求返回 `game_overloaded`，其余请求可继续使用该连接；客户端长期不读取时仍会被断开。
- Game 普通消息队列上限为 1024，另预留 64 个位置给控制与完成消息。认证最多同时执行 64 个；登录读档和在线存档共享 16 个执行名额，存储 RPC（含业务自定义操作）另有每实例 16 个在途调用的上限。没有名额时立即返回 `auth_busy` 或 `storage_busy`。普通业务 handler 仍在 Game 循环中串行执行。
- DB 保留单 worker 和 128 个排队位置。队列满或任务排队过期时不执行；业务版本冲突返回 `profile_conflict`。写入已发送但在截止前拿不到可靠结果时，返回 `storage_result_unknown`（内部业务调用可通过 `errors.Is(err, service_game.ErrStorageResultUnknown)` 判断）。调用方应读取状态，或在业务支持幂等时用同一业务键重试。

`/metrics` 的 `ggs_queue_depth` 在各进程分别表示 Gate 的 Proxy 发送队列、Game 的业务队列、DB 的存储队列深度。`ggs_request_stages_total` 按 `operation` 和 `outcome` 统计 `overloaded`、`deadline` 等结果；`ggs_request_stage_duration_seconds_total` 提供 `game_queue_wait`、`game_auth_execute`、`game_storage_execute`、`db_queue_wait`、`db_load`、`db_save`、`db_storage_execute` 的累计时长。MySQL 另暴露 `ggs_db_pool_wait_total`、`ggs_db_pool_wait_seconds_total` 和 `ggs_db_pool_in_use`。容量是部署基线，延迟分位数与最终容量使用压测结果确定。

## 多 Gate 入口

[`config/haproxy-gate.cfg`](../config/haproxy-gate.cfg) 是长 TCP 入口示例。两个 Gate 使用相同的 etcd、Proxy 和 Game 配置，各自使用独立实例号、`gamegate.port`（示例为 `8891`、`8892`）以及 `--health-addr`（示例为 `127.0.0.1:9891`、`127.0.0.1:9892`）。客户端连 HAProxy 的 `8890`，后端按最少连接分配；容量不同可调整 `weight`。

计划摘流时，先在入口将 Gate 后端置为 `drain`，停止分配新 TCP 连接；已有连接保持在原 Gate，等到部署约定的宽限期后再向 Gate 发送 `SIGTERM`。示例的管理套接字目录 `/run/haproxy` 须由部署流程创建并授权给 HAProxy，摘流命令为 `echo 'set server gates/gate_1 state drain' | socat - UNIX-CONNECT:/run/haproxy/gate-admin.sock`。Gate 停止受理、就绪探针返回 503，并为已转发请求保留最多约 2.25 秒回包窗口。HAProxy 就绪检查走各 Gate 的 `/readyz`；健康检查失败时已有连接继续保留。

## 无状态业务服务试点

构建 `./examples` 后，使用该二进制启动已注册示例路由的 Proxy，再在同一套 etcd 和 Proxy 上启动两个文本规范化实例：

```sh
./GoGameServer run text 1 --health-addr 127.0.0.1:9901
GGS_TEXT_WEIGHT=2 ./GoGameServer run text 2 --health-addr 127.0.0.1:9902
```

该示例没有客户端协议命令。业务接入时在 Game 启动前调用 `EnableBusinessRPC()`，在有界工作协程中通过 `examples/text` 包的 `NormalizeText(ctx, game, request)` 发起带截止时间的调用。这个示例客户端使用框架的 `GameServer.CallBusiness`。实例通过 etcd 租约注册为 `text_N`；相同权重轮询，不同权重按其比例分配。Game 仅从已同步目录选址，Proxy 另检查当前连接和操作权限，只接受绑定为 `game_*` 的连接发起 `text.normalize`；生产部署沿用下节的 Proxy mTLS，避免其他进程冒充受信角色。

`SIGTERM` 后实例停止受理，撤销 etcd 租约，并处理尚未过期的已入队请求。目录收敛前，调用方可能仍选中旧实例；Proxy 不可达、容量拒绝或明确未开始的过期请求可用 `errors.Is(err, service_game.ErrBusinessNotDelivered)` 判断。入队发送后未收到可靠结果则归为 `ErrBusinessResultUnknown`。业务拒绝由 `TextNormalizeResponse.Rejection` 返回。调用不会自动换实例重试。

可使用专用 etcd 运行集成验收：

```sh
GOGAMESERVER_TEST_ETCD_ENDPOINT=127.0.0.1:2379 \
  go test -race ./examples/text -run TestBusinessRPCWithEtcd -count=1
```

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

启用玩家会话的 Game 还需要读写自己的分区租约键和共享的玩家归属前缀，其他角色不需要。以下示例沿用 `game_1` 分区名：

```sh
etcdctl role grant-permission ggs-game-1 readwrite game-partitions/game_1
etcdctl role grant-permission ggs-game-1 readwrite player-owners/ --prefix
```

## 多 Game 路由与同分区重启

同一部署的 Game 使用不同实例编号、同一套 etcd 数据和相同的新玩家分区列表。每个 Game 配置自己的分区。例如，`game_1` 使用：

```toml
[gameserver]
partition = "game_1"
partitions = ["game_1", "game_2"]
```

`game_2` 配置相同的 `partitions`，将 `partition` 改为 `"game_2"`。首次接入多 Game 时，沿用现有 `player-owners/` 中的 `game_N` 值作为逻辑分区名。单 Game 可省略这两项，默认用实例名作为唯一分区。已有归属永久保存在 `player-owners/`；新玩家按稳定玩家 ID 对排序后的分区列表做哈希分配。实例上下线不改变分配。变更列表只影响尚未登记的玩家，迁移已有玩家的归属需要另行执行。

Gate 的 `[gamegate].target` 仅指定首跳 Game；留空时从在线目录轮询。首跳 Game 完成认证并查找归属；若归属在另一分区，Gate 通过受信 Proxy 将已认证玩家 ID 交给目标 Game，目标再次检查归属、读档并创建会话。成功后该连接固定到目标 Game。各 Game 应使用相同的认证策略；多 Game 升级时应一起更新 Gate、Proxy 和 Game。

目标分区不可用时，登录返回 `ownership_unavailable`，或在目录尚未收敛时返回 `game_unavailable`；客户端可退避后重试。若登录结果一直未返回，Gate 在 10 秒后关闭连接，客户端应重连。分区恢复后，重连会按需从 DB 加载已提交的存档；原连接需重新登录，内存房间随旧进程终止。迁移或备份应保留 `player-owners/`。

未配置强制写入校验的部署仍依赖分区租约。同分区重启或离线换实例前，先确认旧进程已停止，再让新实例以相同 `partition` 和相应 etcd 权限启动。启用写入校验的部署按下文交接；玩家分区归属不变。

### 分区写入权交接（5.3）

交接前，所有 DB 实例必须启用[强制事务内写入授权](#强制事务内写入授权52)，并确认游戏没有绕过授权的写入。升级所有 Game、Gate、DB 和 Proxy，使用实例 mTLS。Gate 的 `[gamegate].target` 留空，以便旧实例离线后仍能发现认证首跳。正式启用仍须通过 5.4 的真实链路发布验收。

1. 用不同实例名预启动目标 Game。保持相同的 `[gameserver].partition`、认证策略和 DB 库。设置 `GGS_GAME_HANDOFF_STANDBY=1` 和 `GGS_GAME_WRITE_GENERATION=<旧代次+1>`。从日志取得目标的 32 位十六进制进程标识。待命实例会注册服务，但在交接发布前不会接收该分区登录。
2. 用运维身份执行以下命令。`GGS_MYSQL_HANDOFF_DSN` 指向与 DB 相同的权威库；账号需要常规 schema 检查的读取权限及 `partition_write_authority` 的 `UPDATE` 权限。命令接受 `--etcd`，或使用 `--config` 中的 etcd 地址。

   ```sh
   GoGameServer handoff start west move-west-02 --expected-generation 1 \
     --target game_2 --process "$TARGET_PROCESS" --drain-timeout 5s
   GoGameServer handoff status west move-west-02
   GoGameServer handoff resume west move-west-02 --timeout 30s
   ```

3. 发起后，etcd 先暂停该分区的新登录。旧 Game 收到暂停状态后关闭玩家连接并等待已受理存档结束；到达摘流期限仍未回应，也可推进 MySQL。目标经 Proxy 向强制校验 DB 确认自己的代次后，命令用 etcd 条件事务发布路由；Gate 只路由到有有效就绪租约且注册进程一致的目标。Proxy 或 DB 断连会使目标撤销就绪；无法撤销时由短租约到期。
4. 命令超时或中断后，先查询并用**相同操作 ID**恢复。`phase=paused` 且 `mysql_operation_id` 已等于本次操作 ID，表示新代次已经提交，登录要等发布；恢复不会再次推进代次。若该目标无法恢复，预启动能承接更高代次的进程，再以当前 MySQL 代次和新的操作 ID 发起交接。切回原实例也须使用更高代次。控制状态与 MySQL 不一致时停止并核实，勿手工覆盖授权行或删除交接状态。

etcd 的 `partition-handoffs/` 是已交接分区的路由和暂停状态来源，`partition-handoff-operations/` 持久化操作记录。运维身份需要这两个前缀的读写权限，以及 `services/` 的读权限、就绪前缀的读权限和摘流确认前缀的读写权限。Gate 需读路由状态和 `partition-handoff-ready/`；Game 需读自身分区状态，并可写自己分区下的 `partition-handoff-ready/`、`partition-handoff-drained/`。为不同实例细分权限时，把就绪写权限限定在该实例的子前缀。不要向 Game 或 Gate 授予交接状态写权限。

### 灰度、停用与备份恢复（5.4）

**灰度。** 先备份 MySQL 与 etcd，停止接流并排空旧 DB，迁移 schema，再启动已升级的 Proxy、DB、Game、Gate。核对实例证书、MySQL 分区绑定和写入覆盖（包括领域事务、后台任务、停机排空及直连 SQL）。对能写同一个权威库的所有 DB 同时启用 `GGS_MYSQL_REQUIRE_WRITE_AUTHORITY=1`；该开关按 DB 进程生效，不能用兼容 DB 给同库的其他分区接流。通过初始化授权和业务写入检查后恢复原路由，再按分区安排交接。先选试点分区，按目标延迟预算和实际负载验证后逐批扩大。

**停用。** 暂停发起交接或撤销运维账号的交接权限，保留当前权威写入者、MySQL 强制校验和 etcd 已发布路由。若有进行中的操作，先查询 SQL 是否已推进；能恢复时用原操作 ID 完成，目标不可恢复时按更高代次另起交接。需要停流时在 Gate 入口停止接入并关闭现有连接，同时停掉后台写入者和直连任务。不要回退到会绕过写入校验的版本、删除交接记录或重用旧代次。

**备份与恢复。**

1. 在停写且没有进行中交接的维护窗口记录一致恢复点，备份权威 MySQL（含领域表、分区授权、玩家绑定）和 etcd（含 `player-owners/`、交接及操作记录），记录 schema、MySQL binlog/GTID 恢复位置和每个分区的代次高水位。之后要保留可独立核验后续提交的记录，例如归档 binlog 或独立的高水位日志；运维 CLI 的成功输出不能覆盖已提交但响应丢失的交接。
2. 恢复时保持 Gate 入口关闭，停止 Game、DB 以及后台或直连写入者，隔离旧进程对恢复库和恢复后 etcd 的访问。将 MySQL 恢复到独立实例，使用 binlog 按恢复目标重放并检查 schema、存档、领域数据和绑定。对每个分区核对恢复值、故障前最后提交记录和外部高水位，取其中最大值作为下限。无法确定最后可能提交的代次，或代次已耗尽时，保持停写。
3. 使用隔离的新 etcd 集群重建目录，只从备份迁入已核对的持久玩家归属及其他业务所需的持久数据。旧服务注册、就绪租约和交接路由留在备份中供审计。保持入口关闭，启动新 Gate/DB/Proxy 和非待命 Game，并为每个分区配置**严格高于高水位**的代次；取得新的启动标识后，用运维账号在事务中更新恢复库中的 `partition_write_authority`，写入新进程、新代次和独立恢复操作 ID，并核对更新行数和玩家绑定。新 etcd 上由新 Game 注册该分区路由，DB 继续强制校验。
4. 从隔离验收入口核对每个分区的 MySQL 授权、Game 启动标识、etcd 注册和 Gate 路由。经各 Gate 重连并读到恢复点的预期存档，发起授权测试写入并确认旧凭据/代次无法写入，再恢复业务流量。

**真实链路演练。** Linux 上从仓库根目录执行（需要 MySQL 8.4 服务端与客户端、etcd、OpenSSL、Go 和 protobuf 工具）：

```sh
GGS_DRILL_MAX_INTERRUPTION_MS=5000 GGS_DRILL_WRITES=100 \
  ./scripts/drill-handoff.sh
```

脚本创建独立的 MySQL 数据目录、etcd 数据目录和 mTLS 证书，启动双 Gate、双 Game、Proxy 和 DB。它验证写档与重复请求、计划摘流、两个 Gate 重连读档、经过真实 Proxy 的旧代次请求被 DB 拒绝，以及隔离恢复副本保留存档。输出目录包含日志、指标与恢复用 SQL；默认占用回环 TCP 端口 `19000`–`19010`，可用 `GGS_DRILL_BASE_PORT` 调整。重连耗时从发起命令起计到指定 Gate 成功登录并读档，包含命令和探测开销。脚本只施加可调的串行写入基线；上线验收还须用目标环境的并发、写入比例、锁竞争与中断预算重复验证。

**观测。** 用 `handoff start/resume --metrics` 把本次调用的 Prometheus 指标写到 stderr，stdout 仍是 JSON 状态。阶段包括 `handoff_drain`（确认或超时）、`handoff_generation_update`（MySQL 条件更新，含排他锁等待）、`handoff_target_ready`（观察到新代次至完成发布）、`handoff_recovery`（恢复命令）。进程重启后的阶段从新调用所观察到的状态开始计时；端到端时长使用客户端的重连读档指标。DB `/metrics` 提供 `db_authority_lock` 和 `db_player_binding_lock`（锁定读的总耗时，含执行及网络开销），以及 `db_queue_wait`、`ggs_queue_depth`、`db_save` 或 `db_storage_execute` 的 `write_authority_lost` 次数。以试点实际数据评估中断预算、拒绝原因和 DB 排队。

## Proxy 内部链路 mTLS

在 Proxy、Gate、Game、Login 和 DB 进程分别设置 `GGS_PROXY_TLS=mtls`、`GGS_PROXY_TLS_CA_FILE`、`GGS_PROXY_TLS_CERT_FILE` 和 `GGS_PROXY_TLS_KEY_FILE`。文件使用 PEM 格式。为内部链路使用专用 CA，为每个实例签发独立证书和私钥：

| 进程 | 证书要求 |
| --- | --- |
| Proxy | `serverAuth`；DNS 或 IP SAN 必须匹配 `[proxy].addr` 的主机部分。 |
| Gate、Game、Login、DB、Text | `clientAuth`；唯一的 URI SAN 必须是 `spiffe://gogameserver/service/<实例名>`，如 `spiffe://gogameserver/service/game_1`。 |

Proxy 验证客户端证书后，还会核对 URI SAN 与应用握手声明的实例名。每个内部端口只使用一种传输模式；启用 mTLS 后，不接受明文握手。证书配置不完整时服务启动失败，更新证书后需重启对应进程。开发环境未设置这些变量时继续使用原有回环 TCP。此设置不影响客户端到 Gate 的 TCP 协议和 HTTP 探针。
