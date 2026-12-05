#!/bin/sh
# Runs once, when the PostgreSQL volume is first initialised. burrowDB connects as "burrow", an ordinary role with
# LOGIN and CREATEDB that owns its databases; it is never a superuser, so the dashboard's SQL console and backup
# restore cannot read server files or run programs on the database host. The bootstrap superuser "postgres" loses its
# password: reach it with `docker compose -p burrowdb exec postgres psql -U postgres` (local socket) when needed.
set -eu
psql -X -v ON_ERROR_STOP=1 --username "$POSTGRES_USER" --dbname postgres -v app_pw="$BURROW_APP_PASSWORD" <<'SQL'
CREATE ROLE burrow LOGIN CREATEDB PASSWORD :'app_pw';
ALTER ROLE postgres PASSWORD NULL;
SQL
