#!/usr/bin/env bash
# Rebase engine/ (PocketBase) and optionally dbx/ onto a new upstream tag.
#
#   scripts/upgrade-engine.sh v0.41.0                       # dry run: merge in a temp dir, report conflicts
#   scripts/upgrade-engine.sh v0.41.0 --dbx v1.13.0         # also dbx
#   scripts/upgrade-engine.sh v0.41.0 --apply               # write the merged tree into engine/, then build and test
#   scripts/upgrade-engine.sh v0.41.0 --apply --allow-conflicts   # write it even with conflict markers
#
# How it works: the old upstream tag (engine/UPSTREAM_VERSION) and the new tag are downloaded into a
# temporary directory with `go mod download` (or `git clone` as a fallback). Every file is merged
# three ways: base = old upstream, ours = the current engine/, theirs = the new upstream
# (`git merge-file`). burrowDB-only files are kept. The result is staged in the temp dir; nothing in
# the repository changes without --apply.
#
# This script never commits, pushes or changes git remotes. Review the diff and commit it yourself.
set -euo pipefail

usage() {
  sed -n '2,13p' "$0" | sed 's/^# \{0,1\}//'
  exit 2
}

NEW_TAG=""
DBX_TAG=""
APPLY=0
ALLOW_CONFLICTS=0
RUN_TESTS=1
while [[ $# -gt 0 ]]; do
  case "$1" in
    --dbx) DBX_TAG="${2:?--dbx needs a tag}"; shift 2 ;;
    --apply) APPLY=1; shift ;;
    --allow-conflicts) ALLOW_CONFLICTS=1; shift ;;
    --no-test) RUN_TESTS=0; shift ;;
    -h|--help) usage ;;
    -*) echo "unknown flag: $1" >&2; usage ;;
    *) [[ -z "$NEW_TAG" ]] || usage; NEW_TAG="$1"; shift ;;
  esac
done
[[ -n "$NEW_TAG" ]] || usage

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
command -v go >/dev/null || { echo "go is required" >&2; exit 1; }
command -v git >/dev/null || { echo "git is required (for git merge-file)" >&2; exit 1; }

WORK="$(mktemp -d "${TMPDIR:-/tmp}/burrow-upgrade.XXXXXX")"
echo "work dir: $WORK"
CONFLICTS="$WORK/conflicts.txt"
: >"$CONFLICTS"

# fetch MODULE TAG REPO_URL DEST: put a pristine, writable copy of MODULE@TAG at DEST.
fetch() {
  local module="$1" tag="$2" repo="$3" dest="$4" dir=""
  dir="$(cd "$WORK" && GOWORK=off GOFLAGS=-mod=mod go mod download -json "$module@$tag" 2>/dev/null |
    sed -n 's/^[[:space:]]*"Dir": "\(.*\)",$/\1/p')" || true
  if [[ -n "$dir" && -d "$dir" ]]; then
    cp -R "$dir" "$dest"
  else
    echo "go mod download failed for $module@$tag; cloning $repo" >&2
    git clone --quiet --depth 1 --branch "$tag" "$repo" "$dest"
    rm -rf "$dest/.git"
  fi
  chmod -R u+w "$dest"
  rm -rf "$dest/.github" # not part of the imported tree
}

# list DIR: relative paths of the files under DIR.
list() { (cd "$1" && find . -type f | sed 's#^\./##' | sort); }

is_text() { [[ ! -s "$1" ]] || grep -Iq . "$1"; }

# merge NAME CURRENT_DIR OLD_DIR NEW_DIR OUT_DIR
merge_tree() {
  local name="$1" cur="$2" old="$3" new="$4" out="$5"
  local f n_updated=0 n_added=0 n_deleted=0 n_merged=0 n_conflict=0
  mkdir -p "$out"
  cp -R "$cur/." "$out/"
  { list "$cur"; list "$old"; list "$new"; } | sort -u >"$WORK/$name.files"
  while IFS= read -r f; do
    local c="$cur/$f" o="$old/$f" t="$new/$f" r="$out/$f"
    if [[ -f "$o" && -f "$t" ]]; then
      cmp -s "$o" "$t" && continue                     # unchanged upstream
      if [[ ! -f "$c" ]]; then                          # we deleted it, upstream changed it
        echo "$name/$f: deleted here, changed upstream (left deleted)" >>"$CONFLICTS"; n_conflict=$((n_conflict + 1)); continue
      fi
      if cmp -s "$c" "$o"; then                         # not patched by us: take upstream
        cp "$t" "$r"; n_updated=$((n_updated + 1)); continue
      fi
      if ! is_text "$c" || ! is_text "$t"; then
        echo "$name/$f: binary file patched here and changed upstream (kept ours)" >>"$CONFLICTS"; n_conflict=$((n_conflict + 1)); continue
      fi
      if git merge-file -p -L burrowdb -L "upstream-$OLD" -L "upstream-$TAG" "$c" "$o" "$t" >"$r"; then
        n_merged=$((n_merged + 1))
      else
        echo "$name/$f: conflict (markers written)" >>"$CONFLICTS"; n_conflict=$((n_conflict + 1))
      fi
    elif [[ ! -f "$o" && -f "$t" ]]; then               # new upstream
      if [[ -f "$c" ]] && ! cmp -s "$c" "$t"; then
        if git merge-file -p -L burrowdb -L empty -L "upstream-$TAG" "$c" /dev/null "$t" >"$r"; then
          n_merged=$((n_merged + 1))
        else
          echo "$name/$f: added here and upstream with different content (markers written)" >>"$CONFLICTS"; n_conflict=$((n_conflict + 1))
        fi
      elif [[ ! -f "$c" ]]; then
        mkdir -p "$(dirname "$r")"; cp "$t" "$r"; n_added=$((n_added + 1))
      fi
    elif [[ -f "$o" && ! -f "$t" ]]; then               # removed upstream
      [[ -f "$c" ]] || continue
      if cmp -s "$c" "$o"; then
        rm -f "$r"; n_deleted=$((n_deleted + 1))
      else
        echo "$name/$f: patched here, removed upstream (kept ours; port the patch or delete it)" >>"$CONFLICTS"; n_conflict=$((n_conflict + 1))
      fi
    fi                                                  # only in ours: a burrowDB file, kept
  done <"$WORK/$name.files"
  printf '%s %s -> %s: %d taken from upstream, %d added, %d removed, %d merged, %d need attention\n' \
    "$name" "$OLD" "$TAG" "$n_updated" "$n_added" "$n_deleted" "$n_merged" "$n_conflict"
}

# upgrade NAME MODULE REPO TAG
upgrade() {
  local name="$1" module="$2" repo="$3"
  TAG="$4"
  OLD="$(tr -d '[:space:]' <"$ROOT/$name/UPSTREAM_VERSION")"
  if [[ "$OLD" == "$TAG" ]]; then
    echo "$name is already at $TAG; checking that it still merges cleanly"
  fi
  fetch "$module" "$OLD" "$repo" "$WORK/$name-old"
  fetch "$module" "$TAG" "$repo" "$WORK/$name-new"
  # the version marker is ours, not upstream's
  rm -f "$WORK/$name-old/UPSTREAM_VERSION" "$WORK/$name-new/UPSTREAM_VERSION"
  merge_tree "$name" "$ROOT/$name" "$WORK/$name-old" "$WORK/$name-new" "$WORK/$name-merged"
  echo "$TAG" >"$WORK/$name-merged/UPSTREAM_VERSION"
}

upgrade engine github.com/pocketbase/pocketbase https://github.com/pocketbase/pocketbase.git "$NEW_TAG"
[[ -z "$DBX_TAG" ]] || upgrade dbx github.com/pocketbase/dbx https://github.com/pocketbase/dbx.git "$DBX_TAG"

if [[ -s "$CONFLICTS" ]]; then
  echo
  echo "Files that need attention ($CONFLICTS):"
  sed 's/^/  /' "$CONFLICTS"
fi

if [[ "$APPLY" -eq 0 ]]; then
  echo
  echo "Dry run. Merged trees are in $WORK/engine-merged${DBX_TAG:+ and $WORK/dbx-merged}."
  echo "Compare:  diff -ru $ROOT/engine $WORK/engine-merged"
  echo "Apply:    $0 $NEW_TAG${DBX_TAG:+ --dbx $DBX_TAG} --apply"
  exit 0
fi

if [[ -s "$CONFLICTS" && "$ALLOW_CONFLICTS" -eq 0 ]]; then
  echo "Not applying: resolve the files above in $WORK, or rerun with --allow-conflicts to write the markers into the tree." >&2
  exit 1
fi

for name in engine ${DBX_TAG:+dbx}; do
  # replace the tree with the merged one (files removed upstream disappear too)
  find "$ROOT/$name" -mindepth 1 -maxdepth 1 -exec rm -rf {} +
  cp -R "$WORK/$name-merged/." "$ROOT/$name/"
  echo "wrote $name/ ($(cat "$ROOT/$name/UPSTREAM_VERSION"))"
done

echo
echo "Next: update engine/PATCHES.md, then review with: git diff --stat -- engine dbx"

[[ "$RUN_TESTS" -eq 1 ]] || exit 0
[[ -s "$CONFLICTS" ]] && { echo "Conflict markers present: skipping build and tests."; exit 1; }

cd "$ROOT"
echo "== go build"
go build ./...
echo "== go vet"
go vet ./...
echo "== unit tests"
go test -race ./internal/...
if [[ -n "${PB_TEST_POSTGRES_URL:-}" ]]; then
  echo "== engine and dbx tests on PostgreSQL"
  (cd engine && go test ./...)
  (cd dbx && go test ./...)
else
  echo "PB_TEST_POSTGRES_URL is not set: skipping the engine suite."
  echo "Run: scripts/pg-test/up.sh && source scripts/pg-test/env.sh && (cd engine && go test ./...)"
fi
