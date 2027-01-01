# 配置文件使用说明

本目录提供手动部署的配置模板。从仓库根目录执行下面的命令。文中的 `bin/config/` 是仓库内的目录。

## `config.toml`：服务配置

示例部署使用 `bin/config/config.toml`。仓库中已有该文件，可直接以它为基础修改；如果要从本目录重新复制模板，请先确认不会覆盖已有的部署配置。

```sh
mkdir -p bin/config
cp -n config/config.toml bin/config/config.toml
./bin/GoGameServer --config bin/config/config.toml --cpuprofile= run proxy 1
```

也可以把配置放在其他位置，用 `--config` 指定路径。省略 `--config` 时，程序以**当前工作目录**为基准查找 `config/config.toml`：从 `bin/` 启动时对应 `bin/config/config.toml`。手动启动各角色时，建议显式传入配置路径。

按实际部署修改以下配置：

| 配置项 | 何时修改 |
| --- | --- |
| `[etcd].endpoints` | 填写各服务实际使用的 etcd 地址。配置 TLS 时使用 `https://` 地址。 |
| `[proxy].addr` | 填写 Proxy 的地址和端口，确保需要连接 Proxy 的服务可以访问。 |
| `[gamegate].addr`、`port` | 设置 Gate 监听的地址和端口。多个 Game 实例共存时，设置 `target` 为指定实例名，例如 `game_1`。 |
| `[gameserver].addr` | 如需修改 Game 注册信息中的地址，填入实际地址；它不是 Gate 的监听地址。 |
| `[auth]` | 模板使用 `mode = "demo"`。接入独立 Login 时，将 `mode` 改为 `"login"`，设置 `target`（如 `login_1`）和与 Login 签名密钥对应的 `public_key`。 |
| `[storage]`、`[dbserver]` | 模板默认以 `mode = "off"` 关闭 Game 存档。启用时设 `mode = "db"`，并按需指定 `target`（如 `dbserver_1`）。先执行 MySQL schema 迁移，再给 `dbserver` 注入运行账号的 `GGS_MYSQL_DSN`。省略 `backend` 或保留 `backend = "mysql"`；其他值和非空的 `path` 会使 DB 启动失败。 |

`[rabbitmq]`、`[logingate]` 及模板中未列出的旧服务地址或端口，按所用旧组件的需要配置；当前本地部署流程不需要 RabbitMQ。

## `mysql-migrate.env.example`：MySQL 迁移配置模板

使用 MySQL 时，先创建数据库。将模板复制到仓库外、仅部署账号可读取的位置（文件权限 `0600`），例如首次创建时：

```sh
install -m 600 config/mysql-migrate.env.example "$HOME/mysql-migrate.env"
```

编辑 `$HOME/mysql-migrate.env`，用真实的用户名、密码、主机、端口和库名替换示例值：

- `GGS_MYSQL_DSN`：必填，使用有迁移权限的账号，实际用于连接和建表。
- `GGS_MYSQL_EXPECTED_DSN`：可选。使用独立迁移账号时，建议填写运行账号的 DSN，用于核对两者是否指向相同协议、地址、端口和数据库。它不用于连接。

每行使用 `KEY=VALUE`，不加引号或 `export`。构建后，在启动 `dbserver` 前执行：

```sh
./scripts/build.sh
./bin/GoGameServer migrate --env-file "$HOME/mysql-migrate.env"
```

迁移文件不需要放进 `bin/config/`，也不作为 `dbserver` 的运行配置。迁移成功后，启动 `dbserver` 时仍需单独注入运行账号的 `GGS_MYSQL_DSN`。

如果通过 `scripts/local-stack.sh start` 或 `restart` 启动，脚本会在运行目录生成自己的 `config.toml`，并使用进程环境中的 `GGS_MYSQL_DSN` 和可选的 `GGS_MYSQL_MIGRATION_DSN` 自动迁移，无需复制上述文件。完整步骤见[本地部署文档](../docs/local-deployment.md)。
