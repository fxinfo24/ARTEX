#!/usr/bin/env bash
# Throwaway Postgres for the Go test suite, kept around between runs.
#
# The tests need a real Postgres (the whole db/server suite is PG-backed), and
# they create their own databases: db.SuffixTestDatabase renames the base name per
# package, so the test role must be allowed to CREATE DATABASE. A stock
# postgres:16-alpine container is superuser for that, which is exactly what a
# disposable local database is for — never point this at a real one.
#
# Usage:
#   scripts/test-db.sh up       start the container (idempotent) and wait for it
#   scripts/test-db.sh dsn      print the DSN the tests expect
#   scripts/test-db.sh psql     open a psql shell in it
#   scripts/test-db.sh down     stop and remove the container, keep the volume
#   scripts/test-db.sh purge    remove the container *and* its data volume
#
# The container listens on 127.0.0.1:55432 only. Credentials are deliberately
# fixed and local: artex / apass, base database artextest.
set -euo pipefail

NAME=artex-test-pg
VOLUME=artex-test-pgdata
PORT=55432
USER=artex
PASS=apass
DB=artextest
IMAGE=postgres:16-alpine

dsn() { printf 'postgres://%s:%s@127.0.0.1:%s/%s\n' "$USER" "$PASS" "$PORT" "$DB"; }

running() { [ "$(docker inspect -f '{{.State.Running}}' "$NAME" 2>/dev/null || echo false)" = true ]; }

up() {
  if ! docker inspect "$NAME" >/dev/null 2>&1; then
    docker run -d --name "$NAME" \
      -e POSTGRES_USER="$USER" -e POSTGRES_PASSWORD="$PASS" -e POSTGRES_DB="$DB" \
      -p "127.0.0.1:$PORT:5432" \
      -v "$VOLUME:/var/lib/postgresql/data" \
      --health-cmd "pg_isready -U $USER -d $DB" --health-interval 2s --health-retries 30 \
      "$IMAGE" >/dev/null
    echo "created $NAME"
  elif ! running; then
    docker start "$NAME" >/dev/null
    echo "started $NAME"
  else
    echo "$NAME already running"
  fi
  for _ in $(seq 1 60); do
    if [ "$(docker inspect -f '{{.State.Health.Status}}' "$NAME" 2>/dev/null)" = healthy ]; then
      echo "ready: $(dsn)"
      return 0
    fi
    sleep 1
  done
  echo "error: $NAME did not become healthy" >&2
  docker logs --tail 20 "$NAME" >&2
  return 1
}

case "${1:-up}" in
  up) up ;;
  dsn) dsn ;;
  psql) docker exec -it "$NAME" psql -U "$USER" -d "$DB" "${@:2}" ;;
  down)
    docker rm -f "$NAME" >/dev/null 2>&1 || true
    echo "removed $NAME (data volume $VOLUME kept)"
    ;;
  purge)
    docker rm -f "$NAME" >/dev/null 2>&1 || true
    docker volume rm "$VOLUME" >/dev/null 2>&1 || true
    echo "removed $NAME and $VOLUME"
    ;;
  *)
    echo "usage: $0 {up|dsn|psql|down|purge}" >&2
    exit 2
    ;;
esac