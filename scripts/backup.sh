#!/usr/bin/env bash
# Backup the ARTEX database (and optionally the live data/keys/skills trees).
#
# Usage:
#   scripts/backup.sh [--with-data] [--keep N] [--output-dir DIR]
#
#   --with-data    also archive /app/data, /app/keys and /app/skills from the
#                  running container. Those paths are covered whether they are
#                  bind mounts (./data, ./keys, ./skills) or named Docker
#                  volumes (the desktop override), because the archive is taken
#                  from inside the container. The keys archive contains
#                  secret.key: without it the encrypted columns cannot be
#                  restored, and with it anyone holding the archive can read them.
#   --keep N       number of db dumps to keep (default 14; data archives rotate
#                  to the same count)
#   --output-dir   where to write (default backups/, relative to the repo root)
#
# The database dump runs inside the postgres compose service, so no psql client
# is needed on the host. Restore:
#   gunzip -c backups/artex-db-<ts>.sql.gz | docker compose exec -T postgres \
#     psql -U "$POSTGRES_USER" -d "$POSTGRES_DB"
# Data restore (stack stopped):
#   docker compose run --rm --entrypoint sh artex -c 'cd /app && tar -xzf -' \
#     < backups/artex-data-<ts>.tar.gz
set -euo pipefail
cd "$(dirname "$0")/.."

usage() { sed -n '2,15p' "$0" | sed 's/^# \?//'; }

KEEP=14
OUTPUT_DIR="backups"
WITH_DATA=0
while [ $# -gt 0 ]; do
  case "$1" in
    --keep) KEEP="${2:?}"; shift 2 ;;
    --output-dir) OUTPUT_DIR="${2:?}"; shift 2 ;;
    --with-data) WITH_DATA=1; shift ;;
    -h|--help) usage; exit 0 ;;
    *) echo "unknown option: $1" >&2; usage >&2; exit 2 ;;
  esac
done
# 0* rejects 0, which would make prune delete the dump this run just wrote, and
# leading zeros, which $((KEEP + 1)) would read as octal.
case "$KEEP" in (*[!0-9]*|''|0*) echo "--keep must be a positive integer" >&2; exit 2 ;; esac

# Compose reads .env for credentials; source it for the dump command too.
if [ -f .env ]; then
  set -a
  # shellcheck disable=SC1091
  . ./.env
  set +a
fi
PGUSER_NAME="${POSTGRES_USER:-artex}"
PGDATABASE_NAME="${POSTGRES_DB:-artex}"

mkdir -p "$OUTPUT_DIR"
TS=$(date -u +%Y%m%dT%H%M%SZ)
DB_OUT="$OUTPUT_DIR/artex-db-$TS.sql.gz"
if [ -e "$DB_OUT" ]; then
  echo "refusing to overwrite $DB_OUT" >&2
  exit 1
fi

if ! docker compose exec -T postgres pg_dump -U "$PGUSER_NAME" "$PGDATABASE_NAME" | gzip > "$DB_OUT"; then
  rm -f "$DB_OUT"
  echo "pg_dump failed (is the stack running?)" >&2
  exit 1
fi
gzip -t "$DB_OUT"
echo "wrote $DB_OUT ($(du -h "$DB_OUT" | cut -f1))"

# archive_container_tree copies one absolute path out of the running container.
# Archiving from inside covers both layouts: bind mounts (./data, ./keys,
# ./skills) and named volumes (docker-compose.override.yml), which a host tar
# against ./data silently misses because that directory is empty.
archive_container_tree() {
  local inner_path="$1" out="$2"
  if ! docker compose exec -T artex tar -czf - -C "$inner_path" . >"$out" 2>"$OUTPUT_DIR/.tar.err"; then
    rm -f "$out"
    echo "archive of $inner_path failed:" >&2
    head -5 "$OUTPUT_DIR/.tar.err" >&2
    rm -f "$OUTPUT_DIR/.tar.err"
    exit 1
  fi
  if ! gzip -t "$out"; then
    rm -f "$out"
    echo "archive of $inner_path is corrupt" >&2
    exit 1
  fi
  rm -f "$OUTPUT_DIR/.tar.err"
  echo "wrote $out ($(du -h "$out" | cut -f1))"
}

if [ "$WITH_DATA" -eq 1 ]; then
  if [ -z "$(docker compose ps -q artex 2>/dev/null)" ]; then
    echo "--with-data needs the artex container running (it archives /app/data, /app/keys and /app/skills from inside)" >&2
    exit 1
  fi
  archive_container_tree /app/data "$OUTPUT_DIR/artex-data-$TS.tar.gz"
  # Keys are separate on purpose: secret.key decrypts columns in the database
  # dump, so the two archives are only useful together and should be stored
  # together, under restricted permissions.
  KEYS_OUT="$OUTPUT_DIR/artex-keys-$TS.tar.gz"
  archive_container_tree /app/keys "$KEYS_OUT"
  chmod 600 "$KEYS_OUT"
  archive_container_tree /app/skills "$OUTPUT_DIR/artex-skills-$TS.tar.gz"
  echo "NOTE: $KEYS_OUT holds secret.key — store it with the database dump and protect it" >&2
fi

prune() {
  ls -1t "$OUTPUT_DIR"/"$1" 2>/dev/null | tail -n +$((KEEP + 1)) | while IFS= read -r old; do
    echo "pruning $old"
    rm -f "$old"
  done
}
prune 'artex-db-*.sql.gz'
if [ "$WITH_DATA" -eq 1 ]; then
  prune 'artex-data-*.tar.gz'
  prune 'artex-keys-*.tar.gz'
  prune 'artex-skills-*.tar.gz'
fi
echo "backup complete ($KEEP newest kept)"
