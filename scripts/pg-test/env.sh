# shellcheck shell=bash
# Source this file: the environment the engine test suite runs with (see up.sh).
export BURROW_TEST_PG_PORT="${BURROW_TEST_PG_PORT:-55433}" BURROW_TEST_PGB_PORT="${BURROW_TEST_PGB_PORT:-56433}"
export POSTGRES_URL="postgres://user:pass@127.0.0.1:${BURROW_TEST_PGB_PORT}/postgres?sslmode=disable"
export POSTGRES_DIRECT_URL="postgres://user:pass@127.0.0.1:${BURROW_TEST_PG_PORT}/postgres?sslmode=disable"
export PB_POSTGRES_URL="$POSTGRES_URL" PB_POSTGRES_DIRECT_URL="$POSTGRES_DIRECT_URL"
export PB_TEST_POSTGRES_URL="$POSTGRES_URL" PB_TEST_POSTGRES_DIRECT_URL="$POSTGRES_DIRECT_URL"
export PB_TEST_POSTGRES_ADMIN_URL="$POSTGRES_DIRECT_URL"
# Backups need pg_dump/pg_restore; without local client tools, run them in the test container.
if ! command -v pg_dump >/dev/null 2>&1; then
  _burrow_pgt="$(cd "$(dirname "${BASH_SOURCE[0]:-$0}")" && pwd)/bin/pg-tool"
  export BURROW_PG_DUMP="$_burrow_pgt pg_dump" BURROW_PG_RESTORE="$_burrow_pgt pg_restore"
fi
