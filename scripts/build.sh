#!/bin/bash
set -euo pipefail

# 默认输出保留给已有入口，本地部署可提供独立的二进制路径。
output="${1:-./bin/GoGameServer}"

cd "$(dirname "$0")/.."
./scripts/gen-proto-go.sh
mkdir -p "$(dirname "$output")"

go build -o "$output" ./src/main/
