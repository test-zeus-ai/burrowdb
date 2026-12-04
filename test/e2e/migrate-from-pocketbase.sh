#!/usr/bin/env bash
# End to end: a stock PocketBase app on SQLite moves to burrowDB and back.
#
#   test/e2e/migrate-from-pocketbase.sh POCKETBASE_BINARY [STACK_DIR]
#
# 1. seeds a stock PocketBase (SQLite) with users, relations, JSON, selects, files, a view and unicode, through the
#    burrow CLI (which talks to any PocketBase);
# 2. migrates data.db into the local stack's PostgreSQL (`burrow migrate-from-pocketbase all`) and copies the files;
# 3. serves the migrated database with burrowDB and compares both APIs record by record (apidiff);
# 4. exports PostgreSQL back to SQLite and checks the round trip with canonical checksums (verify-sqlite), then
#    starts stock PocketBase on the exported file.
#
# Needs a stack from `burrow up local` (its PostgreSQL is reached on the compose network) and the burrowdb image.
set -euo pipefail
PB_BIN="$(cd "$(dirname "$1")" && pwd)/$(basename "$1")"
STACK_DIR="${2:-$HOME/.burrow/stacks/local}"
IMAGE="${BURROW_IMAGE:-burrowdb:local}"
BURROW="${BURROW_BIN:-burrow}"
NET=burrowdb_default
set -a; source "$STACK_DIR/.env"; set +a
PG="postgres://burrow:${POSTGRES_PASSWORD}@postgres:5432/postgres?sslmode=disable"
WORK="$(mktemp -d)"
PB_PORT=18092
BD_PORT=18091
SU_EMAIL=migrate@example.com
SU_PASS='Migrate-Passw0rd!'
DATA_DB="burrow_mig_$(date +%s)"
fail() { echo "FAIL: $*" >&2; exit 1; }
cleanup() {
  [[ -n "${PB_PID:-}" ]] && kill "$PB_PID" 2>/dev/null || true
  [[ -n "${PB2_PID:-}" ]] && kill "$PB2_PID" 2>/dev/null || true
  docker rm -f burrow-mig >/dev/null 2>&1 || true
  docker compose -p burrowdb -f "$STACK_DIR/docker-compose.yml" exec -T postgres \
    psql -q -U burrow -d postgres -c "DROP DATABASE IF EXISTS ${DATA_DB} WITH (FORCE)" -c "DROP DATABASE IF EXISTS ${DATA_DB}_aux WITH (FORCE)" >/dev/null 2>&1 || true
}
trap cleanup EXIT

echo "== 1. seed stock PocketBase (SQLite) in $WORK/pb"
mkdir -p "$WORK/pb"
"$PB_BIN" superuser upsert "$SU_EMAIL" "$SU_PASS" --dir "$WORK/pb/pb_data" >/dev/null
"$PB_BIN" serve --http "127.0.0.1:$PB_PORT" --dir "$WORK/pb/pb_data" >"$WORK/pb.log" 2>&1 & PB_PID=$!
for _ in $(seq 1 50); do curl -fs "127.0.0.1:$PB_PORT/api/health" >/dev/null && break; sleep 0.2; done
export BURROW_HOME="$WORK/home"
pb() { "$BURROW" --url "http://127.0.0.1:$PB_PORT" -o json "$@"; }
BURROW_PASSWORD="$SU_PASS" pb login --email "$SU_EMAIL" >/dev/null
USERS_ID=$(pb collections get users | python3 -c 'import json,sys;print(json.load(sys.stdin)["id"])')
pb collections create "{\"name\":\"posts\",\"type\":\"base\",\"listRule\":\"\",\"viewRule\":\"\",
  \"fields\":[{\"name\":\"title\",\"type\":\"text\",\"required\":true},{\"name\":\"views\",\"type\":\"number\"},
  {\"name\":\"published\",\"type\":\"bool\"},{\"name\":\"at\",\"type\":\"date\"},{\"name\":\"meta\",\"type\":\"json\"},
  {\"name\":\"tags\",\"type\":\"select\",\"maxSelect\":3,\"values\":[\"go\",\"sql\",\"ops\"]},
  {\"name\":\"author\",\"type\":\"relation\",\"collectionId\":\"$USERS_ID\",\"maxSelect\":1},
  {\"name\":\"cover\",\"type\":\"file\",\"maxSelect\":1,\"maxSize\":1048576},
  {\"name\":\"created\",\"type\":\"autodate\",\"onCreate\":true},{\"name\":\"updated\",\"type\":\"autodate\",\"onCreate\":true,\"onUpdate\":true}],
  \"indexes\":[\"CREATE INDEX idx_posts_views ON posts (views)\"]}" >/dev/null
POSTS_ID=$(pb collections get posts | python3 -c 'import json,sys;print(json.load(sys.stdin)["id"])')
pb collections create "{\"name\":\"comments\",\"type\":\"base\",\"listRule\":\"\",\"viewRule\":\"\",
  \"fields\":[{\"name\":\"body\",\"type\":\"editor\"},{\"name\":\"post\",\"type\":\"relation\",\"collectionId\":\"$POSTS_ID\",\"maxSelect\":1,\"cascadeDelete\":true}]}" >/dev/null
pb collections create '{"name":"post_stats","type":"view","listRule":"","viewRule":"",
  "viewQuery":"SELECT p.id, p.title, COUNT(c.id) AS comments FROM posts p LEFT JOIN comments c ON c.post = p.id GROUP BY p.id"}' >/dev/null
for i in 1 2 3; do
  pb records create users "{\"email\":\"user$i@example.com\",\"password\":\"Passw0rd-$i\",\"passwordConfirm\":\"Passw0rd-$i\",\"name\":\"User $i ✓\"}" >/dev/null
done
U1=$(pb records list users --sort email | python3 -c 'import json,sys;print(json.load(sys.stdin)["items"][0]["id"])')
printf 'cover image bytes %s' "$RANDOM" > "$WORK/cover.txt"
for i in $(seq 1 40); do
  pb records create posts "{\"title\":\"Post $i — ünïcödé 🐹\",\"views\":$((i*7)),\"published\":$([[ $((i%2)) == 0 ]] && echo true || echo false),
    \"at\":\"2026-0$((i%9+1))-1$((i%9)) 10:00:00.123Z\",\"meta\":{\"n\":$i,\"nested\":{\"ok\":true,\"list\":[1,\"two\",null]}},
    \"tags\":[\"go\",\"sql\"],\"author\":\"$U1\"}" $([[ $i -le 5 ]] && echo --file "cover=$WORK/cover.txt") >/dev/null
done
P1=$(pb records list posts --sort views | python3 -c 'import json,sys;print(json.load(sys.stdin)["items"][0]["id"])')
for i in $(seq 1 15); do pb records create comments "{\"body\":\"<p>comment $i</p>\",\"post\":\"$P1\"}" >/dev/null; done
pb records list post_stats --filter "id = '$P1'" | grep -q '"comments": 15' || fail "view on SQLite"
echo "   seeded: $(pb records list posts | python3 -c 'import json,sys;print(json.load(sys.stdin)["totalItems"])') posts, 15 comments, 3 users, 5 files"

run() { docker run --rm --network "$NET" -v "$WORK:/work" "$IMAGE" "$@"; }

# The maintenance window: stop writes, take the snapshot the migration reads.
kill "$PB_PID"; wait "$PB_PID" 2>/dev/null || true; PB_PID=
mkdir -p "$WORK/snap" && cp "$WORK/pb/pb_data/data.db"* "$WORK/snap/"

echo "== 2. migrate into PostgreSQL ($DATA_DB) and copy the files"
run migrate-from-pocketbase preflight -sqlite /work/snap/data.db
run migrate-from-pocketbase all -sqlite /work/snap/data.db -pg-url "$PG" -data-db "$DATA_DB" -aux-db "${DATA_DB}_aux" -report /work/report.json \
  > "$WORK/migrate.log" 2>&1 || { tail -30 "$WORK/migrate.log"; fail "migrate"; }
tail -3 "$WORK/migrate.log"
mkdir -p "$WORK/bd_data"
run migrate-from-pocketbase files -from /work/pb/pb_data/storage -to /work/bd_data/storage

echo "== 3. export straight back to SQLite and prove the round trip against the snapshot"
run export-to-sqlite -pg-url "$PG" -data-db "$DATA_DB" -template /work/snap/data.db -out /work/roundtrip.db
run migrate-from-pocketbase verify-sqlite -sqlite /work/snap/data.db -other /work/roundtrip.db -pg-url "$PG" -data-db "$DATA_DB" || fail "round trip checksums"
echo "== 4. serve the migrated database with burrowDB and compare both APIs"
"$PB_BIN" serve --http "127.0.0.1:$PB_PORT" --dir "$WORK/pb/pb_data" >>"$WORK/pb.log" 2>&1 & PB_PID=$!
for _ in $(seq 1 50); do curl -fs "127.0.0.1:$PB_PORT/api/health" >/dev/null && break; sleep 0.2; done
docker run -d --name burrow-mig --network "$NET" -p "127.0.0.1:$BD_PORT:8090" -v "$WORK/bd_data:/data" \
  -e BURROW_POSTGRES_URL="$PG" -e BURROW_DATA_DB="$DATA_DB" -e BURROW_AUX_DB="${DATA_DB}_aux" -e BURROW_REALTIME_BRIDGE=false \
  "$IMAGE" >/dev/null
for _ in $(seq 1 100); do curl -fs "127.0.0.1:$BD_PORT/readyz" >/dev/null && break; sleep 0.3; done
curl -fs "127.0.0.1:$BD_PORT/readyz" >/dev/null || { docker logs burrow-mig | tail -20; fail "migrated server not ready"; }
run migrate-from-pocketbase apidiff -sqlite /work/snap/data.db -a "http://host.docker.internal:$PB_PORT" -b "http://burrow-mig:8090" \
  -user "$SU_EMAIL" -pass "$SU_PASS" -sample 40 -pages 3 || fail "apidiff"
bd() { "$BURROW" --url "http://127.0.0.1:$BD_PORT" -o json "$@"; }
BURROW_PASSWORD="$SU_PASS" bd login --email "$SU_EMAIL" >/dev/null || fail "superuser login on burrowDB"
BURROW_PASSWORD='Passw0rd-1' bd login --collection users --email user1@example.com >/dev/null || fail "user password hash did not survive"
BURROW_PASSWORD="$SU_PASS" bd login --email "$SU_EMAIL" >/dev/null
bd records list post_stats --filter "id = '$P1'" | grep -q '"comments": 15' || fail "view on PostgreSQL"
COVER=$(bd records list posts --filter 'cover != ""' --per-page 1 | python3 -c 'import json,sys;i=json.load(sys.stdin)["items"][0];print(i["id"]+" "+i["cover"])')
bd files download posts ${COVER} -O "$WORK/cover.out" >/dev/null && cmp -s "$WORK/cover.txt" "$WORK/cover.out" || fail "file not served after migration"
bd records list posts --filter 'meta.nested.ok = true && views > 100 && tags ~ "sql"' | grep -q totalItems || fail "json/select filter"
echo "   apidiff clean, logins, view, files and JSON filters work on burrowDB"

echo "== 5. stock PocketBase on the exported file"
kill "$PB_PID"; wait "$PB_PID" 2>/dev/null || true; PB_PID=
mkdir -p "$WORK/pb2/pb_data" && cp "$WORK/roundtrip.db" "$WORK/pb2/pb_data/data.db" && cp -R "$WORK/pb/pb_data/storage" "$WORK/pb2/pb_data/"
"$PB_BIN" serve --http "127.0.0.1:$PB_PORT" --dir "$WORK/pb2/pb_data" >"$WORK/pb2.log" 2>&1 & PB2_PID=$!
for _ in $(seq 1 50); do curl -fs "127.0.0.1:$PB_PORT/api/health" >/dev/null && break; sleep 0.2; done
N=$(curl -fs "127.0.0.1:$PB_PORT/api/collections/posts/records?perPage=1" | python3 -c 'import json,sys;print(json.load(sys.stdin)["totalItems"])')
[[ "$N" == 40 ]] || fail "stock PocketBase on the exported file sees $N posts"
echo "   stock PocketBase serves the exported file: $N posts"
echo "PASS: PocketBase -> burrowDB -> PocketBase"
