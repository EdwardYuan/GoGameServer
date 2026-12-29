# GoGameServer

[![License: MITNC-1.1](https://img.shields.io/badge/License-MITNC--1.1-red.svg)](https://github.com/the-shop/mitnc/blob/v1.1/LICENSE)

a simple message driven game server in go.

### Build

Build with Go 1.26 or later. Generated protobuf files are kept locally.
Install `protoc` and put `protoc-gen-go` on your `PATH`:

```sh
go install google.golang.org/protobuf/cmd/protoc-gen-go@v1.36.12
./scripts/build.sh
```

To generate the Go types without building the server, run
`./scripts/gen-proto-go.sh` before `go test ./...`.

### Run

Linux 本地完整环境（etcd、Proxy、Login、DB、Game、Gate）。先创建 MySQL 开发数据库并导出 `GGS_MYSQL_DSN`，详见 [MySQL 存档](docs/local-deployment.md#mysql-存档)。

```sh
./scripts/local-stack.sh start
./scripts/local-stack.sh credentials
./scripts/local-stack.sh stop
```

依赖、端口、重启和排障说明见 [本地部署](docs/local-deployment.md)。

### JetBrains Open Source licenses

`GoGameServer` had been being developed with `GoLand` IDE under the **free JetBrains Open Source license(s)** granted by JetBrains.

<a href="https://www.jetbrains.com/?from=gnet" target="_blank"><img src="https://resources.jetbrains.com/storage/products/company/brand/logos/jb_beam.png" width="250" align="middle"/></a>







