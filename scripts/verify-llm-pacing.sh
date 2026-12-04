#!/usr/bin/env bash
# Measure the spacing between LLM call *starts* in the llm_usage ledger, so a
# provider refill (a daily free-tier reset) can be verified with one command:
# every call must succeed and no two starts may be closer than the paced interval.
#
# Why the start and not `ts`: ts is when the call finished, so the distance
# between two ts values is the paced interval minus (or plus) the difference in
# durations. Two calls that started exactly one interval apart report a smaller
# gap whenever the earlier one was slower, which reads as "the pacer fired early"
# when it did not. started_at (migration 0020) records the request start itself;
# rows written before it existed are recovered exactly as ts - latency_ms.
#
# Usage:
#   scripts/verify-llm-pacing.sh [minutes] [min_gap_seconds]
#
#   minutes          look-back window (default 60)
#   min_gap_seconds  the spacing that must hold (default 3.1, i.e. 20/min + 5%)
#
# Environment:
#   ARTEX_PG_CONTAINER  Postgres container to query (default artex-postgres-1)
#
# Exit status: 0 when at least one call is in the window and no two starts are
# closer than min_gap_seconds, 1 otherwise — so it can gate a check.
set -euo pipefail

MINUTES="${1:-60}"
MIN_GAP="${2:-3.1}"
CONTAINER="${ARTEX_PG_CONTAINER:-artex-postgres-1}"

case "$MINUTES" in ''|*[!0-9]*) echo "minutes must be a whole number, got '$MINUTES'" >&2; exit 2 ;; esac
case "$MIN_GAP" in ''|*[!0-9.]*) echo "min_gap_seconds must be a number, got '$MIN_GAP'" >&2; exit 2 ;; esac

if ! docker inspect -f '{{.State.Running}}' "$CONTAINER" >/dev/null 2>&1; then
  echo "postgres container '$CONTAINER' is not running" >&2
  exit 2
fi

# The query must either come back with nine fields or say why not: a broken query
# (an old schema, a wrong container) must never read as "pacing held".
if ! OUT=$(docker exec -i "$CONTAINER" sh -c 'PGPASSWORD="$POSTGRES_PASSWORD" psql -U "$POSTGRES_USER" -d "$POSTGRES_DB" -At -F" " -v ON_ERROR_STOP=1 -v mins="$1" -v min_gap="$2" -f -' _ "$MINUTES" "$MIN_GAP" <<'SQL'
WITH s AS (
  SELECT COALESCE(started_at, ts - make_interval(secs => COALESCE(latency_ms, 0) / 1000.0)) AS start,
         status
    FROM llm_usage
   WHERE COALESCE(started_at, ts - make_interval(secs => COALESCE(latency_ms, 0) / 1000.0))
         > now() - interval '1 minute' * :mins
), g AS (
  SELECT start, status, EXTRACT(epoch FROM start - LAG(start) OVER (ORDER BY start)) AS gap
    FROM s
)
SELECT COUNT(*),
       COUNT(*) FILTER (WHERE gap IS NULL),
       COUNT(*) FILTER (WHERE gap IS NOT NULL),
       COALESCE(ROUND(MIN(gap)::numeric, 3), 0),
       COALESCE(ROUND(percentile_cont(0.05) WITHIN GROUP (ORDER BY gap)::numeric, 3), 0),
       COALESCE(ROUND(percentile_cont(0.5) WITHIN GROUP (ORDER BY gap)::numeric, 3), 0),
       COUNT(*) FILTER (WHERE gap IS NOT NULL AND gap < :min_gap),
       COUNT(*) FILTER (WHERE status = 'ok'),
       COUNT(*) FILTER (WHERE status = 'error')
  FROM g;
SQL
); then
  echo "reading llm_usage failed (is the database migrated, and is '$CONTAINER' the right container?)" >&2
  exit 2
fi

read -r CALLS FIRST PACED MIN_GAP_SEEN P05 MEDIAN UNDER OK ERR <<< "$OUT"
case "${CALLS:-x}${PACED:-x}${UNDER:-x}${OK:-x}${ERR:-x}" in
  '' | *[!0-9]*) echo "unexpected query output: '${OUT}'" >&2; exit 2 ;;
esac

echo "window:   last ${MINUTES} minute(s)"
echo "required: no two call starts closer than ${MIN_GAP}s"
echo "calls:    ${CALLS} (${OK} ok, ${ERR} error)"
echo "spacing:  min ${MIN_GAP_SEEN}s | p05 ${P05}s | median ${MEDIAN}s over ${PACED} consecutive pair(s)"

if [ "$CALLS" -eq 0 ]; then
  echo "FAIL: no LLM calls in the window — nothing was verified" >&2
  exit 1
fi
if [ "$UNDER" -ne 0 ]; then
  echo "FAIL: ${UNDER} pair(s) started closer than ${MIN_GAP}s" >&2
  exit 1
fi
if [ "$OK" -eq 0 ]; then
  echo "FAIL: every call in the window failed (pacing held, but the provider refused all of them)" >&2
  exit 1
fi
echo "PASS: pacing held and ${OK} call(s) succeeded"
