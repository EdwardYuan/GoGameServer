#!/usr/bin/env bash
set -euo pipefail

cd "$(dirname "$0")/.."

if ! command -v protoc >/dev/null 2>&1; then
  echo "未找到 protoc，请先安装 protobuf-compiler" >&2
  exit 1
fi

if ! command -v protoc-gen-go >/dev/null 2>&1; then
  echo "未找到 protoc-gen-go，请先执行: go install google.golang.org/protobuf/cmd/protoc-gen-go@v1.36.12" >&2
  exit 1
fi

protoc -I=./proto --go_out=./src/pb --go_opt=paths=source_relative ./proto/internal.proto
protoc -I=./src/game/pb --go_out=./src/game/pb --go_opt=paths=source_relative \
  ./src/game/pb/person.proto ./src/game/pb/room.proto
protoc -I=./examples/text --go_out=./examples/text --go_opt=paths=source_relative ./examples/text/text.proto
protoc -I=./src/service_game/sessionpb --go_out=./src/service_game/sessionpb --go_opt=paths=source_relative \
  ./src/service_game/sessionpb/session.proto

echo "Protobuf generation completed."
