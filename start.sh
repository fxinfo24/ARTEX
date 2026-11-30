#!/bin/sh
# ARTEX supervisor start script (Linux / macOS / Docker ENTRYPOINT)
#
# Usage:
#   ./start.sh                       run in the foreground (Ctrl-C to stop)
#   nohup ./start.sh >artex.log 2>&1 &   run persistently in the background
#   ./start.sh -addr :9000           extra arguments are passed through to artex as-is
#
# It does exactly one thing: run artex and, once the process exits, decide by exit code whether to relaunch it.
#
#   0      user stopped normally  -> exit the loop
#   other  crash               -> rerun after backoff (1→2→4... up to 60 seconds)
set -u

cd "$(dirname "$0")" || exit 1

BIN=./artex
[ -x "$BIN" ] || { echo "[artex] executable $BIN not found" >&2; exit 1; }

# Preflight: refuse to start on a half-filled secrets file.
#
# Under Docker the secrets arrive from secrets.env via `env_file:` — POSTGRES_PASSWORD
# (Postgres) and ARTEX_PG_PASSWORD (this server), which must be the same value. When
# either is missing the failure otherwise surfaces much later as a vague database
# authentication error, or as Postgres silently keeping the password it was first
# initialised with. Only checked when the env-var configuration path is actually in use,
# so a local run driven by config.json is unaffected.
preflight_secrets() {
	status=0
	if [ -n "${ARTEX_PG_HOST:-}" ] && [ -z "${ARTEX_PG_DSN:-}" ] && [ -z "${ARTEX_PG_PASSWORD:-}" ]; then
		echo "[artex] refusing to start: ARTEX_PG_PASSWORD is empty." >&2
		echo "[artex] The Docker deployment reads it from secrets.env; see secrets.env.example." >&2
		echo "[artex]   cp secrets.env.example secrets.env && chmod 600 secrets.env" >&2
		status=1
	fi
	if [ -n "${POSTGRES_PASSWORD:-}" ] && [ -n "${ARTEX_PG_PASSWORD:-}" ] && [ "$POSTGRES_PASSWORD" != "$ARTEX_PG_PASSWORD" ]; then
		echo "[artex] refusing to start: POSTGRES_PASSWORD and ARTEX_PG_PASSWORD differ." >&2
		echo "[artex] Postgres and ARTEX must share one password; set both lines in secrets.env." >&2
		status=1
	fi
	return $status
}

preflight_secrets || exit 1

MAX_DELAY=60

child=0
stopping=0

# Forward stop signals to artex itself.
#
# Under Docker this is required: docker stop sends SIGTERM only to PID 1 (this script),
# never to the child. Without forwarding, artex never sees the signal and cannot shut down gracefully; after 10 seconds it gets
# hard-killed by SIGKILL and any running task is cut off mid-flight.
forward() {
	stopping=1
	if [ "$child" -ne 0 ]; then
		kill -TERM "$child" 2>/dev/null || true
	fi
}
trap forward INT TERM

delay=1
while :; do
	"$BIN" "$@" &
	child=$!

	# A signal interrupts wait and makes it return >128. At that point the child is still shutting down gracefully;
	# wait must be called once more to get its real exit code.
	wait "$child"
	code=$?
	if [ "$code" -gt 128 ]; then
		wait "$child"
		code=$?
	fi
	child=0

	if [ "$stopping" -eq 1 ]; then
		echo "[artex] stopped"
		exit 0
	fi

	case "$code" in
		0)
			echo "[artex] exited normally"
			exit 0
			;;
		*)
			echo "[artex] abnormal exit (code=$code), restarting in ${delay}s" >&2
			sleep "$delay"
			delay=$((delay * 2))
			[ "$delay" -gt "$MAX_DELAY" ] && delay=$MAX_DELAY
			;;
	esac
done
