#!/usr/bin/env bash
set -euo pipefail

root="$(cd "$(dirname "$0")/.." && pwd)"
server="${1:-$root/bin/GoGameServer}"
database="${GGS_LOCAL_MYSQL_DATABASE:-ggs_dev}"
port="${GGS_LOCAL_MYSQL_PORT:-3306}"
migration_password="${GGS_LOCAL_MYSQL_MIGRATION_PASSWORD:?请设置本地迁移密码}"
runtime_password="${GGS_LOCAL_MYSQL_RUNTIME_PASSWORD:?请设置本地运行密码}"

fail() { echo "$*" >&2; exit 1; }
[[ -x $server ]] || fail "找不到可执行文件：$server"
[[ $database =~ ^[a-z][a-z0-9_]{0,23}$ ]] || fail "本地库名须为 1–24 位小写字母、数字或下划线，且以字母开头"
[[ $port =~ ^[1-9][0-9]{0,4}$ ]] && (( port <= 65535 )) || fail "无效的本地 MySQL 端口"
for password in "$migration_password" "$runtime_password"; do
  [[ $password =~ ^[a-zA-Z0-9_]{16,64}$ ]] || fail "本地密码须为 16–64 位字母、数字或下划线"
done
[[ $migration_password != "$runtime_password" ]] || fail "迁移和运行密码必须不同"

migrator="${database}_migrate"
runtime="${database}_run"
admin=(mysql --no-defaults --login-path=ggs-local-admin --protocol=TCP
  --host=127.0.0.1 --port="$port" --batch)

"${admin[@]}" <<SQL
CREATE DATABASE IF NOT EXISTS \`$database\` CHARACTER SET utf8mb4;
CREATE USER IF NOT EXISTS '$migrator'@'127.0.0.1' IDENTIFIED BY '$migration_password';
CREATE USER IF NOT EXISTS '$runtime'@'127.0.0.1' IDENTIFIED BY '$runtime_password';
GRANT CREATE, SELECT ON \`$database\`.player_profiles TO '$migrator'@'127.0.0.1';
GRANT CREATE, SELECT, INSERT, UPDATE ON \`$database\`.schema_version TO '$migrator'@'127.0.0.1';
GRANT CREATE, SELECT, REFERENCES ON \`$database\`.partition_write_authority TO '$migrator'@'127.0.0.1';
GRANT CREATE, SELECT ON \`$database\`.player_partition_bindings TO '$migrator'@'127.0.0.1';
SQL

target="tcp(127.0.0.1:$port)/$database"
GGS_MYSQL_DSN="$migrator:$migration_password@$target" \
  GGS_MYSQL_EXPECTED_DSN="$runtime:$runtime_password@$target" "$server" migrate

"${admin[@]}" <<SQL
GRANT SELECT ON \`$database\`.schema_version TO '$runtime'@'127.0.0.1';
GRANT SELECT, INSERT, UPDATE ON \`$database\`.player_profiles TO '$runtime'@'127.0.0.1';
GRANT SELECT ON \`$database\`.partition_write_authority TO '$runtime'@'127.0.0.1';
GRANT SELECT ON \`$database\`.player_partition_bindings TO '$runtime'@'127.0.0.1';
SQL
