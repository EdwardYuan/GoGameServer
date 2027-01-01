#!/bin/bash
set -euo pipefail

cd "$(dirname "$0")" || exit 1
mkdir -p log

BIN="./GoGameServer"
CONFIG_FILE="config/config.toml"
STARTED_PIDS=()

if [[ ! -x "$BIN" ]]; then
  echo "missing executable: $BIN"
  echo "run ../build.sh first"
  exit 1
fi

if [[ ! -f "$CONFIG_FILE" ]]; then
  echo "missing config file: $CONFIG_FILE"
  exit 1
fi

config_value() {
  local section="$1"
  local key="$2"
  awk -F '=' -v section="[$section]" -v key="$key" '
    $0 == section { in_section = 1; next }
    /^\[/ { in_section = 0 }
    in_section && $1 ~ ("^[[:space:]]*" key "[[:space:]]*$") {
      value = substr($0, index($0, "=") + 1)
      sub(/[[:space:]]*#.*/, "", value)
      gsub(/[[:space:]\"]/, "", value)
      print value
      exit
    }
  ' "$CONFIG_FILE"
}

host_from_addr() {
  local addr="$1"
  echo "${addr%%:*}"
}

port_from_addr() {
  local addr="$1"
  echo "${addr##*:}"
}

is_port_open() {
  local host="$1"
  local port="$2"
  (:</dev/tcp/"$host"/"$port") >/dev/null 2>&1
}

etcd_ready() {
  etcdctl --endpoints="$etcd_url" --dial-timeout=1s --command-timeout=1s \
    endpoint health >/dev/null 2>&1
}

start_etcd() {
  if is_port_open "$etcd_host" "$etcd_port"; then
    if command -v etcdctl >/dev/null && ! etcd_ready; then
      echo "etcd health check failed for $etcd_url"
      return 1
    fi
    echo "using existing etcd at $etcd_url"
    return 0
  fi

  if [[ "$etcd_url" != http://* || ( "$etcd_host" != 127.0.0.1 && "$etcd_host" != localhost ) ]]; then
    echo "etcd is not reachable at $etcd_url; start the configured etcd first"
    return 1
  fi
  if ! command -v etcd >/dev/null || ! command -v etcdctl >/dev/null; then
    echo "install etcd and etcdctl to start local etcd automatically"
    return 1
  fi

  local peer_port=$((10#$etcd_port + 1))
  if ((peer_port > 65535)); then
    peer_port=65534
  fi
  local peer_url="http://127.0.0.1:$peer_port"
  local log_file="log/etcd.bootstrap.log"
  local pid attempt
  echo "starting etcd..."
  etcd --name local --data-dir "data/etcd-$etcd_port" \
    --listen-client-urls "$etcd_url" --advertise-client-urls "$etcd_url" \
    --listen-peer-urls "$peer_url" --initial-advertise-peer-urls "$peer_url" \
    --initial-cluster "local=$peer_url" >"$log_file" 2>&1 &
  pid=$!
  STARTED_PIDS+=("$pid")

  for ((attempt = 1; attempt <= 30; attempt++)); do
    kill -0 "$pid" 2>/dev/null || break
    if etcd_ready; then
      echo "etcd is ready at $etcd_url"
      return 0
    fi
    sleep 1
  done
  echo "etcd failed to start at $etcd_url; last log lines from $log_file:"
  tail -n 40 "$log_file" || true
  return 1
}

wait_for_port() {
  local name="$1"
  local host="$2"
  local port="$3"
  local attempts="${4:-30}"

  for ((i = 1; i <= attempts; i++)); do
    if is_port_open "$host" "$port"; then
      echo "$name is ready on $host:$port"
      return 0
    fi
    sleep 1
  done

  echo "timeout waiting for $name on $host:$port"
  return 1
}

start_service() {
  local service="$1"
  local idx="$2"
  local host="$3"
  local port="$4"

  if is_port_open "$host" "$port"; then
    echo "$service already running on $host:$port"
    return 0
  fi

  echo "starting $service..."
  "$BIN" run "$service" "$idx" >"log/${service}_${idx}.bootstrap.log" 2>&1 &
  local pid=$!
  STARTED_PIDS+=("$pid")

  if ! wait_for_port "$service" "$host" "$port"; then
    echo "last log lines from log/${service}_${idx}.bootstrap.log:"
    tail -n 40 "log/${service}_${idx}.bootstrap.log" || true
    exit 1
  fi
}

cleanup() {
  if [[ ${#STARTED_PIDS[@]} -eq 0 ]]; then
    return
  fi
  echo "stopping background services..."
  for pid in "${STARTED_PIDS[@]}"; do
    kill "$pid" >/dev/null 2>&1 || true
  done
}

trap cleanup EXIT INT TERM

gate_host="$(config_value gamegate addr)"
gate_port="$(config_value gamegate port)"
proxy_addr="$(config_value proxy addr)"
proxy_host="$(host_from_addr "$proxy_addr")"
proxy_port="$(port_from_addr "$proxy_addr")"
etcd_addr="$(config_value etcd endpoints)"
etcd_url="$etcd_addr"
if [[ "$etcd_url" != *://* ]]; then
  etcd_url="http://$etcd_url"
fi
if [[ ! "$etcd_url" =~ ^https?://([[:alnum:]._-]+):([0-9]{1,5})$ ]]; then
  echo "expected a single etcd host:port in $CONFIG_FILE"
  exit 1
fi
etcd_host="${BASH_REMATCH[1]}"
etcd_port="${BASH_REMATCH[2]}"
if ((10#$etcd_port < 1 || 10#$etcd_port > 65535)); then
  echo "invalid etcd port: $etcd_port"
  exit 1
fi

start_etcd
start_service proxy 0 "$proxy_host" "$proxy_port"
start_service gate 0 "$gate_host" "$gate_port"

echo "starting game..."
"$BIN" run game 1
