#!/bin/bash
set -euo pipefail

cd "$(dirname "$0")/.."
./scripts/gen-proto-go.sh
mkdir -p bin

go build -o "./bin/GoGameServer" ./src/main/
