#!/bin/bash
set -euo pipefail

cd "$(dirname "$0")"
mkdir -p bin

go build -o "./bin/GoGameServer" ./src/main/
