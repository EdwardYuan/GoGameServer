#!/usr/bin/env bash
set -euo pipefail
umask 077

root="$(cd "$(dirname "$0")/.." && pwd)"
action="${1:-}"
case "$action" in
  build|start|stop|restart|credentials) ;;
  *) echo "用法: $0 {build|start|stop|restart|credentials}" >&2; exit 2 ;;
esac

fail() { echo "$*" >&2; exit 1; }
[[ -r /proc/$$/stat ]] || fail "本地启动脚本需要 Linux /proc"
command -v flock >/dev/null || fail "未找到 flock（util-linux）"
state="${GGS_LOCAL_DIR:-$root/.local-stack}"
mkdir -p "$state"
state="$(cd "$state" && pwd -P)"
cd "$state"
mkdir -p logs

# 串行执行生命周期操作；子进程不继承锁。
exec 9>.lock
flock -n 9 || fail "另一个本地部署命令正在执行：$state"
roles=(etcd proxy login dbserver game gate)
export LC_ALL=C
unset GGS_LOGIN_SEED GGS_LOGIN_ACCOUNTS
if [[ $action == start || $action == restart ]]; then
  mysql_dsn="${GGS_MYSQL_DSN:?请先设置 GGS_MYSQL_DSN，指向已创建的本地 MySQL 数据库}"
  migration_dsn="${GGS_MYSQL_MIGRATION_DSN:-$mysql_dsn}"
fi
unset GGS_MYSQL_DSN GGS_MYSQL_MIGRATION_DSN GGS_MYSQL_EXPECTED_DSN

require_commands() {
  local tool
  for tool in "$@"; do
    command -v "$tool" >/dev/null || fail "未找到依赖：$tool"
  done
}

# PID 可能已被复用，用内核记录的启动时间识别进程，忽略已退出的僵尸进程。
start_time() {
  local stat fields
  IFS= read -r stat 2>/dev/null < "/proc/$1/stat" || return 1
  read -ra fields <<< "${stat##*) }"
  [[ ${fields[0]} != Z ]] || return 1
  printf '%s\n' "${fields[19]}"
}

running() {
  local saved current boot
  [[ -f "$1.pid" ]] || return 1
  read -r pid saved boot < "$1.pid" || return 1
  [[ $pid =~ ^[1-9][0-9]*$ && $boot == "$boot_id" ]] || return 1
  current="$(start_time "$pid")" || return 1
  [[ $current == "$saved" ]]
}

boot_id="$(cat /proc/sys/kernel/random/boot_id)"

stop_stack() {
  local role i deadline failed=0
  for ((i=${#roles[@]}-1; i>=0; i--)); do
    role="${roles[i]}"
    if running "$role"; then
      kill -TERM "$pid" 2>/dev/null || true
      deadline=$((SECONDS + 15))
      while running "$role" && ((SECONDS < deadline)); do sleep 0.1; done
      if running "$role"; then
        echo "$role 停止超时，保留进程记录：$state/$role.pid" >&2
        failed=1
        continue
      fi
    fi
    rm -f "$role.pid"
  done
  return "$failed"
}

build_server() {
  require_commands go
  "$root/scripts/build.sh" "$state/GoGameServer" ./examples
}

load_credentials() {
  mapfile -t credentials < credentials.local
  [[ ${#credentials[@]} == 5 ]] || fail "凭证文件格式错误：$state/credentials.local"
}

launch() {
  local role="$1" started
  shift
  nohup "$@" </dev/null >"logs/$role.log" 2>&1 9>&- &
  pid=$!
  started="$(start_time "$pid")" || fail "$role 启动失败：$state/logs/$role.log"
  printf '%s %s %s\n' "$pid" "$started" "$boot_id" > "$role.pid"
}

wait_for() {
  local role="$1" deadline=$((SECONDS + 25))
  shift
  while running "$role" && ((SECONDS < deadline)); do
    if "$@" && running "$role"; then return; fi
    sleep 0.1
  done
  fail "$role 未能启动：$state/logs/$role.log"
}

start_stack() {
  local role port client peer proxy gate health_base offset
  for role in "${roles[@]}"; do
    if running "$role"; then fail "$role 已在运行，请使用 restart 或 stop"; fi
  done
  require_commands etcd etcdctl go
  client="${GGS_ETCD_PORT:-2359}"
  peer="${GGS_ETCD_PEER_PORT:-2360}"
  proxy="${GGS_PROXY_PORT:-9100}"
  gate="${GGS_GATE_PORT:-8890}"
  health_base="${GGS_HEALTH_BASE_PORT:-0}"
  local -a ports=("$client" "$peer" "$proxy" "$gate")
  local -A health_ports=()
  if [[ $health_base != 0 ]]; then
    [[ $health_base =~ ^[1-9][0-9]{0,4}$ ]] && ((health_base <= 65531)) || fail "无效探针起始端口：$health_base"
    offset=0
    for role in proxy login dbserver game gate; do
      port=$((health_base + offset))
      health_ports[$role]="$port"
      ports+=("$port")
      offset=$((offset + 1))
    done
  fi
  local -A used_ports=()
  for port in "${ports[@]}"; do
    [[ $port =~ ^[1-9][0-9]{0,4}$ ]] && ((port <= 65535)) || fail "无效端口：$port"
    [[ ! ${used_ports[$port]+used} ]] || fail "端口重复：$port"
    used_ports[$port]=1
    if ( : > "/dev/tcp/127.0.0.1/$port" ) 2>/dev/null; then
      fail "本地端口已被占用：$port"
    fi
  done
  build_server

  if [[ ! -f credentials.local ]]; then
    (cd "$root" && go run ./scripts/login-example --local) > credentials.tmp
    mv credentials.tmp credentials.local
  fi
  load_credentials
  # 所有角色使用同一份配置；MySQL 凭证仅通过环境传入。
  cat > config.toml <<EOF
[etcd]
endpoints = "127.0.0.1:$client"
[proxy]
addr = "127.0.0.1:$proxy"
[gamegate]
addr = "127.0.0.1"
port = "$gate"
target = "game_1"
[auth]
mode = "login"
target = "login_1"
public_key = "${credentials[0]}"
[storage]
mode = "db"
target = "dbserver_1"
[dbserver]
backend = "mysql"
EOF

  if ! GGS_MYSQL_DSN="$migration_dsn" GGS_MYSQL_EXPECTED_DSN="$mysql_dsn" "$state/GoGameServer" \
    --config "$state/config.toml" --cpuprofile= migrate >logs/migrate.log 2>&1; then
    fail "MySQL 迁移失败：$state/logs/migrate.log"
  fi

  # 启动失败时按逆序回收本次进程，保留日志、凭证和数据供下次使用。
  trap 'result=$?; stop_stack || true; exit "$result"' EXIT
  trap 'exit 130' INT
  trap 'exit 143' TERM
  launch etcd etcd --name local --data-dir etcd \
    --listen-client-urls "http://127.0.0.1:$client" --advertise-client-urls "http://127.0.0.1:$client" \
    --listen-peer-urls "http://127.0.0.1:$peer" --initial-advertise-peer-urls "http://127.0.0.1:$peer" \
    --initial-cluster "local=http://127.0.0.1:$peer"
  wait_for etcd etcd_ready "$client"
  local -a service
  for role in proxy login dbserver game gate; do
    service=("$state/GoGameServer" --config "$state/config.toml" --cpuprofile=)
    if [[ ${health_ports[$role]+enabled} ]]; then
      service+=(--health-addr "127.0.0.1:${health_ports[$role]}")
    fi
    if [[ $role == login ]]; then
      GGS_LOGIN_SEED="${credentials[1]}" GGS_LOGIN_ACCOUNTS="${credentials[2]}" \
        launch "$role" "${service[@]}" run "$role" 1
    elif [[ $role == dbserver ]]; then
      GGS_MYSQL_DSN="$mysql_dsn" launch "$role" "${service[@]}" run "$role" 1
    else
      launch "$role" "${service[@]}" run "$role" 1
    fi
    wait_for "$role" grep -Fq "GoGameServer service ${role}_1 started" "logs/$role.log"
  done
  trap - EXIT INT TERM
  echo "本地服务已启动：Gate 127.0.0.1:$gate，日志 $state/logs"
}

etcd_ready() {
  etcdctl --endpoints="http://127.0.0.1:$1" --dial-timeout=1s --command-timeout=1s \
    endpoint health >/dev/null 2>&1
}

case "$action" in
  build) build_server ;;
  start) start_stack ;;
  stop) stop_stack ;;
  restart) stop_stack; start_stack ;;
  credentials)
    [[ -f credentials.local ]] || fail "请先启动本地服务以生成凭证"
    load_credentials
    printf 'alice: %s\nbob: %s\n' "${credentials[3]}" "${credentials[4]}"
    ;;
esac
