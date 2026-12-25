
# GoGameServer
a simple message driven game server in go.

### Requirement

* gnet
* RabbitMQ
* redis
* etcd
### Build

Generated protobuf files are kept locally. Install `protoc` and put `protoc-gen-go`
on your `PATH`:

```sh
go install google.golang.org/protobuf/cmd/protoc-gen-go@v1.36.12
./scripts/build.sh
```

To generate the Go types without building the server, run
`./scripts/gen-proto-go.sh` before `go test ./...`.

### Run
* Linux
* Mac
* Windows

### JetBrains Open Source licenses

`GoGameServer` had been being developed with `GoLand` IDE under the **free JetBrains Open Source license(s)** granted by JetBrains.

<a href="https://www.jetbrains.com/?from=gnet" target="_blank"><img src="https://resources.jetbrains.com/storage/products/company/brand/logos/jb_beam.png" width="250" align="middle"/></a>







