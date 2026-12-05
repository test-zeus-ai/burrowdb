#!/usr/bin/env bash
# Starts the PostgreSQL 17 + pgbouncer pair the engine test suite runs on, published on 127.0.0.1 only (test
# credentials user/pass, fsync off: never expose these).
#
#   postgres 17, collation C, jit=off       127.0.0.1:${BURROW_TEST_PG_PORT:-55433}   direct: DDL, LISTEN, admin
#   pgbouncer, transaction mode             127.0.0.1:${BURROW_TEST_PGB_PORT:-56433}  pooled: everything else
#
# Containers burrow-test-pg and burrow-test-pgbouncer on network burrow-test-net. down.sh removes them.
set -euo pipefail
here="$(cd "$(dirname "$0")" && pwd)"
repo="$(cd "$here/../.." && pwd)"
PG_PORT="${BURROW_TEST_PG_PORT:-55433}"
PGB_PORT="${BURROW_TEST_PGB_PORT:-56433}"
PG_IMAGE="${BURROW_TEST_PG_IMAGE:-postgres:17}"
PGB_IMAGE="${BURROW_TEST_PGB_IMAGE:-edoburu/pgbouncer:v1.24.1-p1}"

docker network create burrow-test-net >/dev/null 2>&1 || true
if ! docker ps --format '{{.Names}}' | grep -qx burrow-test-pg; then
  docker rm -fv burrow-test-pg >/dev/null 2>&1 || true
  docker run -d --name burrow-test-pg --network burrow-test-net --shm-size=1g \
    -e POSTGRES_USER=user -e POSTGRES_PASSWORD=pass -e POSTGRES_INITDB_ARGS="--locale=C --encoding=UTF8" \
    --tmpfs /var/lib/postgresql/data:rw,size=3g \
    -p "127.0.0.1:${PG_PORT}:5432" "$PG_IMAGE" \
    -c jit=off -c max_connections=600 -c shared_buffers=256MB -c fsync=off -c synchronous_commit=off \
    -c full_page_writes=off >/dev/null
fi
for _ in $(seq 1 60); do docker exec burrow-test-pg pg_isready -U user >/dev/null 2>&1 && break; sleep 1; done
sleep 2

cfg="$(mktemp -d)"
cat > "$cfg/pgbouncer.ini" <<INI
[databases]
* = host=burrow-test-pg port=5432
[pgbouncer]
listen_addr = 0.0.0.0
listen_port = 5432
auth_type = plain
auth_file = /etc/pgbouncer/userlist.txt
pool_mode = transaction
max_client_conn = 5000
default_pool_size = 20
reserve_pool_size = 5
max_db_connections = 100
max_user_connections = 200
max_prepared_statements = 200
server_login_retry = 1
query_wait_timeout = 30
ignore_startup_parameters = extra_float_digits,application_name
admin_users = user
INI
echo '"user" "pass"' > "$cfg/userlist.txt"
docker rm -fv burrow-test-pgbouncer >/dev/null 2>&1 || true
docker run -d --name burrow-test-pgbouncer --network burrow-test-net -p "127.0.0.1:${PGB_PORT}:5432" \
  -v "$cfg/pgbouncer.ini:/etc/pgbouncer/pgbouncer.ini:ro" -v "$cfg/userlist.txt:/etc/pgbouncer/userlist.txt:ro" \
  "$PGB_IMAGE" >/dev/null

# Template databases for the engine's test fixture (tests.NewTestApp clones them per test).
psq() { docker exec -i burrow-test-pg psql -q -U user "$@"; }
psq -d postgres -c 'drop database if exists pb_tpl_data with (force)' -c 'drop database if exists pb_tpl_aux with (force)' \
  -c "create database pb_tpl_data encoding 'UTF8' lc_collate 'C' lc_ctype 'C' template template0" \
  -c "create database pb_tpl_aux encoding 'UTF8' lc_collate 'C' lc_ctype 'C' template template0"
fx="$repo/engine/tests/data"
psq -d pb_tpl_data < "$fx/data.pg-dump.sql" >/dev/null 2>&1 || true
psq -d pb_tpl_aux  < "$fx/auxiliary.pg-dump.sql" >/dev/null 2>&1 || true
psq -d pb_tpl_data < "$here/tpl_fix.sql" >/dev/null
psq -d pb_tpl_aux  < "$here/tpl_fix_aux.sql" >/dev/null
echo "direct  postgres://user:pass@127.0.0.1:${PG_PORT}/postgres?sslmode=disable"
echo "pooled  postgres://user:pass@127.0.0.1:${PGB_PORT}/postgres?sslmode=disable"
