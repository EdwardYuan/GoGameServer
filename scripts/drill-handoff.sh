#!/usr/bin/env bash
# Disposable loopback-only 5.4 drill. Never connects to a deployment database.
set -euo pipefail
umask 077
root="$(cd "$(dirname "$0")/.." && pwd)"
base="${GGS_DRILL_BASE_PORT:-19000}"
budget="${GGS_DRILL_MAX_INTERRUPTION_MS:?Set the client interruption budget in milliseconds}"
writes="${GGS_DRILL_WRITES:-20}"
[[ $base =~ ^[1-9][0-9]{3,4}$ && $base -le 65525 && $budget =~ ^[1-9][0-9]{0,5}$ && $writes =~ ^[1-9][0-9]{0,5}$ ]] || {
  echo "Invalid base port, interruption budget, or write count" >&2
  exit 2
}
for tool in go protoc protoc-gen-go mysqld mysql mysqladmin mysqldump etcd curl openssl; do
  command -v "$tool" >/dev/null || { echo "Missing dependency: $tool" >&2; exit 2; }
done

work="$(mktemp -d "${TMPDIR:-/tmp}/ggs-handoff-drill.XXXXXX")"
echo "Drill logs and metrics: $work"
pids=()
cleanup() {
  local index
  for ((index=${#pids[@]}-1; index>=0; index--)); do
    if [[ ${pids[index]} != 0 ]]; then kill "${pids[index]}" 2>/dev/null || true; fi
  done
  wait || true
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
(
  cd "$root"
  ./scripts/gen-proto-go.sh
  go build -o "$work/server" ./src/main
  go build -o "$work/probe" ./scripts/handoff-probe
)
cd "$work"
# The drill boots newly generated credentials and does not use deployment auth.
unset GGS_ETCD_USERNAME GGS_ETCD_PASSWORD GGS_ETCD_CA_FILE GGS_MYSQL_EXPECTED_DSN
unset GGS_GAME_WRITE_GENERATION GGS_GAME_HANDOFF_STANDBY
endpoint="127.0.0.1:$base"
proxy="127.0.0.1:$((base+2))"
gate1="127.0.0.1:$((base+3))"
gate2="127.0.0.1:$((base+4))"
export GGS_MYSQL_DSN="root@unix($work/mysql.sock)/drill"
export GGS_MYSQL_HANDOFF_DSN="$GGS_MYSQL_DSN" GGS_MYSQL_REQUIRE_WRITE_AUTHORITY=1

await() {
  local attempt
  for attempt in {1..100}; do
    if "$@" >/dev/null 2>&1; then return; fi
    sleep .15
  done
  "$@"
}
sql() { mysql --no-defaults --socket="$work/mysql.sock" -uroot "$@"; }
mysqld --no-defaults --initialize-insecure --user="$(id -un)" --datadir="$work/mysql" >mysql-init.log 2>&1
mysqld --no-defaults --user="$(id -un)" --datadir="$work/mysql" --socket="$work/mysql.sock" \
  --pid-file="$work/mysql.pid" --skip-networking --mysqlx=OFF --log-error="$work/mysql.log" &
pids+=("$!")
await mysqladmin --no-defaults --socket="$work/mysql.sock" -uroot ping
[[ $(sql -NBe 'SELECT VERSION()') == 8.4.* ]] || { echo "MySQL 8.4 is required" >&2; exit 1; }
sql -e 'CREATE DATABASE drill;'
./server migrate

etcd --data-dir "$work/etcd" --listen-client-urls "http://$endpoint" --advertise-client-urls "http://$endpoint" \
  --listen-peer-urls "http://127.0.0.1:$((base+1))" >etcd.log 2>&1 &
pids+=("$!")
await curl -fs "http://$endpoint/health"

write_config() {
  local port=$1
  cat <<EOF
[gameserver]
addr="127.0.0.1"
partition="west"
partitions=["west"]
[gamegate]
addr="127.0.0.1"
port="$port"
[auth]
mode="demo"
[storage]
mode="db"
target="dbserver_1"
[dbserver]
backend="mysql"
[etcd]
endpoints="$endpoint"
[proxy]
addr="$proxy"
EOF
}
write_config "$((base+3))" >config.toml
mkdir gate2
write_config "$((base+4))" >gate2/config.toml

openssl req -x509 -newkey rsa:2048 -nodes -keyout ca.key -out ca.crt -subj '/CN=handoff-drill' -days 1 >certs.log 2>&1
for instance in proxy_1 dbserver_1 game_1 game_2 gate_1 gate_2; do
  if [[ $instance == proxy_1 ]]; then
    printf '%s\n' 'extendedKeyUsage=serverAuth' 'subjectAltName=IP:127.0.0.1' >"$instance.ext"
  else
    printf '%s\n' 'extendedKeyUsage=clientAuth' "subjectAltName=URI:spiffe://gogameserver/service/$instance" >"$instance.ext"
  fi
  openssl req -new -newkey rsa:2048 -nodes -keyout "$instance.key" -out "$instance.csr" -subj "/CN=$instance" >>certs.log 2>&1
  openssl x509 -req -in "$instance.csr" -CA ca.crt -CAkey ca.key -CAcreateserial -days 1 \
    -extfile "$instance.ext" -out "$instance.crt" >>certs.log 2>&1
done
export GGS_PROXY_TLS=mtls GGS_PROXY_TLS_CA_FILE="$work/ca.crt"

start() {
  local svc="$1" index="$2" probe="$3" directory="${4:-$work}" instance="${1}_${2}"
  (
    cd "$directory"
    export GGS_PROXY_TLS_CERT_FILE="$work/$instance.crt" GGS_PROXY_TLS_KEY_FILE="$work/$instance.key"
    exec "$work/server" --config config.toml --cpuprofile '' --health-addr "127.0.0.1:$probe" run "$svc" "$index"
  ) >"$instance.log" 2>&1 &
  last_pid=$!
  pids+=("$last_pid")
}
ready() { await curl -fs "http://127.0.0.1:$1/readyz"; }
process_id() {
  await grep -q '进程标识=' "$1.log"
  sed -n 's/.*进程标识=\([0-9a-f]\{32\}\).*/\1/p' "$1.log"
}
start proxy 1 "$((base+5))"
ready "$((base+5))"
start dbserver 1 "$((base+6))"
ready "$((base+6))"
GGS_GAME_WRITE_GENERATION=1 start game 1 "$((base+7))"
old_pid=$last_pid
old_index=$((${#pids[@]}-1))
old="$(process_id game_1)"
[[ $old =~ ^[0-9a-f]{32}$ ]]
sql drill -e "INSERT INTO partition_write_authority VALUES ('west',1,'game_1',UNHEX('$old'),'init');
              INSERT INTO player_partition_bindings VALUES ('alice','west');"
ready "$((base+7))"
start gate 1 "$((base+8))"
start gate 2 "$((base+9))" "$work/gate2"
ready "$((base+8))"
ready "$((base+9))"
./probe -addr "$gate1" -mode write -count "$writes"
./probe -addr "$gate2" -mode read -count "$writes"
mysqldump --no-defaults --socket="$work/mysql.sock" -uroot --single-transaction --no-tablespaces drill >backup.sql

GGS_GAME_WRITE_GENERATION=2 GGS_GAME_HANDOFF_STANDBY=1 start game 2 "$((base+10))"
target="$(process_id game_2)"
[[ $target =~ ^[0-9a-f]{32}$ ]]
start_ms="$(date +%s%3N)"
./server handoff start west drill-02 --etcd "$endpoint" --expected-generation 1 --target game_2 \
  --process "$target" --drain-timeout 8s --metrics >handoff.json 2>handoff.prom
grep -q 'operation="handoff_drain",outcome="acknowledged"' handoff.prom

# Measure conservatively from command invocation through a fresh client read
# at each Gate. Use sequential logins because this demo allows one session per player.
for gate in "$gate1" "$gate2"; do
  await ./probe -addr "$gate" -mode read -count "$writes"
  elapsed=$(( $(date +%s%3N) - start_ms ))
  echo "gate=$gate reconnect_with_profile_ms=$elapsed (budget=$budget)"
  printf 'ggs_drill_reconnect_with_profile_seconds{gate="%s"} %d.%03d\n' \
    "$gate" "$((elapsed/1000))" "$((elapsed%1000))" >>client.prom
  ((elapsed <= budget)) || { echo "Interruption budget exceeded" >&2; exit 1; }
done

# Stop the real old instance (Proxy reserves one connection per instance).
# Reconnect a probe with that sandbox instance's certificate and exact old
# process ID, so the stale write reaches MySQL authorization through Proxy.
kill "$old_pid"
wait "$old_pid"
pids[old_index]=0
GGS_PROXY_TLS_CERT_FILE="$work/game_1.crt" GGS_PROXY_TLS_KEY_FILE="$work/game_1.key" \
  ./probe -addr "$proxy" -mode stale -process "$old" -count "$writes"
[[ $(sql -NB drill -e "SELECT generation FROM partition_write_authority WHERE partition_id='west'") == 2 ]]
[[ $(sql -NB drill -e "SELECT CONCAT(name, ':', revision) FROM player_profiles WHERE player_id='alice'") == "Before-$writes:$writes" ]]
./server handoff resume west drill-02 --etcd "$endpoint" --metrics >resume.json 2>resume.prom
grep -q 'operation="handoff_recovery",outcome="ok"' resume.prom
curl -fs "http://127.0.0.1:$((base+6))/metrics" >db.prom
grep -q 'operation="db_save",outcome="write_authority_lost"} 3$' db.prom
grep -q 'operation="db_authority_lock",outcome="ok"' db.prom
grep -q 'operation="db_queue_wait",outcome="accepted"' db.prom

# Restore the pre-handoff snapshot to a separate offline database and use
# the live sandbox's later generation as the independent high-water mark.
sql -e 'CREATE DATABASE drill_restore;'
sql drill_restore <backup.sql
[[ $(sql -NB drill_restore -e "SELECT generation FROM partition_write_authority WHERE partition_id='west'") == 1 ]]
high_water="$(sql -NB drill -e "SELECT generation FROM partition_write_authority WHERE partition_id='west'")"
restore_process="$(openssl rand -hex 16)"
sql drill_restore -e "UPDATE partition_write_authority SET generation=$((high_water+1)), game_instance='game_3',
                      process_id=UNHEX('$restore_process'), operation_id='restore-drill' WHERE partition_id='west';"
[[ $(sql -NB drill_restore -e "SELECT generation FROM partition_write_authority WHERE partition_id='west'") == 3 ]]
[[ $(sql -NB drill_restore -e "SELECT CONCAT(name, ':', revision) FROM player_profiles WHERE player_id='alice'") == "Before-$writes:$writes" ]]
echo "PASS: both Gates reloaded the committed profile; DB fenced all stale writes; isolated restore preserved data."
