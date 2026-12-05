# ARTEX operations

## 1. Startup

Docker (recommended):

```bash
cp .env.example .env          # set POSTGRES_PASSWORD; optionally an LLM key
docker compose up -d --build
docker compose logs artex | grep "Setup token"
```

Open `http://localhost:8787`. The first visit to `/setup` asks for the one-time setup
token printed at startup (`[auth] no admin password is set. Setup token for the /setup
page: ...` in `server/auth.go`).

From source (no embedded UI):

```bash
go run ./cmd/artex                       # backend only, 127.0.0.1:8787
cd web && npm run dev                    # UI on :5173, /api proxied to the backend
# or: ./dev.sh                           # both, plus the traffic proxy on :8788
```

The process prints one `[config] snapshot {...}` line at startup. It is the authoritative
record of the effective configuration: config path, DSN source and **redacted** DSN,
data/skill/key directories, listen address, proxy, noise profile, untrusted-output
boundary and trusted proxies. No password or token value is ever logged there.

## 2. Configuration precedence

| Setting | Resolution order | Code |
| --- | --- | --- |
| Config file | `ARTEX_CONFIG` → `./config.json` → `config.json` next to the binary | `config.Path` |
| PostgreSQL DSN | `ARTEX_PG_DSN` → `ARTEX_PG_HOST` / `ARTEX_PG_PORT` / `ARTEX_PG_USER` / `ARTEX_PG_PASSWORD` / `ARTEX_PG_DBNAME` / `ARTEX_PG_SSLMODE` → `database.dsn` → assembled `host/port/user/password/dbname` | `config.PostgresDSN` |
| Skill directory | `ARTEX_SKILL_DIR` → `skill_dir` → `<binary dir>/skills` | `config.SkillDir` |
| JWT / secret key directory | `ARTEX_JWT_KEY_DIR` → `<binary dir>` (never the browsable data dir) | `config.KeyDir` |
| Secret encryption key | `ARTEX_SECRET_KEY` → `<key dir>/secret.key` → newly generated key file | `db.InitSecrets` |
| Noise profile | `ARTEX_NOISE_PROFILE` (`off` default; `quiet`, `balanced`, `aggressive`), also settable in UI | `egress.ProfileFromEnv` |
| Untrusted-output boundary | on by default; `ARTEX_UNTRUSTED_BOUNDARY=0\|false\|off\|no` disables it | `agent/untrusted_boundary.go` |
| Trusted proxies for login rate limit | `ARTEX_TRUSTED_PROXIES` (comma-separated IPs/CIDRs; empty trusts none) | `server.ParseTrustedProxies` |
| Target user agent | `ARTEX_TARGET_USER_AGENT` (applied by non-`off` noise profiles) | `egress.ProfileByName` |
| Budgets | `ARTEX_TASK_BUDGET_TOKENS` / `_TURNS`, `ARTEX_INTENT_BUDGET_TOKENS` / `_TURNS` | `agent/budget.go` |
| Live model judge test | `ARTEX_REVIEW_LIVE_CONFIG` (opt-in integration test only) | `server/intercept_live_test.go` |

Agent profiles, providers, notifications and other runtime settings live in the database
and are edited in **System → LLM / Settings / Notify**, not in `config.json`.

## 3. Backup and restore

```bash
scripts/backup.sh                       # database dump only, 14 rotations
scripts/backup.sh --with-data --keep 30 # also archive the data/ bind mount
```

The dump runs inside the `postgres` compose service, so no host `psql` is needed. Restore:

```bash
gunzip -c backups/artex-db-<ts>.sql.gz | docker compose exec -T postgres \
  psql -U "$POSTGRES_USER" -d "$POSTGRES_DB"
```

Back up the key directory as well: without it, JWTs cannot be verified and sealed
secrets cannot be decrypted. Keep it outside the database backup but under the same
access controls.

## 4. Key rotation

- **`jwt.key`** — signing key for the 7-day HS256 session tokens. Replacing it
  invalidates every existing session; all users must log in again. Existing key files
  are never overwritten by startup (`loadOrCreateJWTKey`).
- **`secret.key`** (or `ARTEX_SECRET_KEY`) — AES-256-GCM key for API keys, MCP env,
  task credentials and captured auth headers. Startup never overwrites an existing key.
  If it changes, values sealed under the old key cannot be decrypted (the code returns
  an error rather than leaking ciphertext as plaintext). Re-enter those secrets in the
  UI, or keep the previous key available until the migration is complete.

Plan a short maintenance window for either rotation.

## 5. Diagnostics and local verification

- `GET /api/health` — liveness, build version and provider health.
- `GET /api/logs`, `GET /api/logs/stream` — live backend log sink; the UI shows it under
  **System → Logs**. The startup snapshot line is here too.
- `scripts/verify.sh` — reproduces the CI checks locally (gofmt, build, vet, tests,
  web type-check and unit tests, shellcheck, python checks). `--full` adds `-race` and
  the web static build; `--go-only` / `--web-only` narrow the run.
- `scripts/verify-llm-pacing.sh [minutes] [min_gap_seconds]` — reads the provider's call
  spacing out of `llm_usage` and exits non-zero if two calls started closer than the
  required interval (default 60 minutes, 3.1 s), if nothing was recorded, or if every call
  failed. Use it after a free-tier window reopens (e.g. the daily reset at 00:00 UTC) to
  tell "the quota is back" apart from "pacing is broken". Measure the request start, not
  `ts`: `ts` is written at completion, so the distance between two `ts` values is the
  interval minus the difference in durations and reads as a violation whenever the earlier
  call was slower — on one 463-call window, `ts` gaps showed 122 violations where the real
  start-to-start gaps were all at or above 3.118 s. `llm_usage.started_at` (migration 0020)
  records the start; rows older than it are recovered as `ts - latency_ms`.
- `./scripts/backup.sh --help` — backup options.

When Postgres is not configured, database-dependent tests skip themselves; that is
expected. Set `ARTEX_PG_DSN` to run them. CI uses `go test -p 1 ./...` because test
packages share a Postgres service and use suffixed per-package databases
(`SuffixTestDatabase`).

For a local database that persists between runs, `scripts/test-db.sh up` starts a
disposable `postgres:16-alpine` container on `127.0.0.1:55432` (role `artex`, base
database `artextest`, superuser so the per-package suffixed databases can be
created) and `scripts/test-db.sh dsn` prints the matching DSN:

```bash
scripts/test-db.sh up
export ARTEX_PG_DSN="$(scripts/test-db.sh dsn)"
go test -p 1 ./db ./server
```

`down` removes the container but keeps its data volume; `purge` removes both. Never
point `ARTEX_PG_DSN` at a database you care about — the tests create and drop rows
in it.

## 6. Migration ledger repair

The startup migration check requires every `schema_migrations` row to name a file
this binary ships, with the same name *and* SHA-256 (`db/migrate.go`). A database
that was migrated by a file that was later renumbered fails the boot with:

```
open stores: apply migrations: migration 0015: database records file 0015_task_budget.sql
but this binary has 0015_chat_bridges.sql
```

The ledger, not the schema, is wrong in that case: the objects still exist. Repair
only the row — never `DROP` objects to make the check pass.

1. Identify the recorded file by its checksum, e.g.
   `git show <commit>:db/migrations/<old>.sql | shasum -a 256` over
   `git rev-list --all`, and confirm what it contained.
2. Confirm its statements are reproduced by the migration that replaced it (the
   `IF NOT EXISTS` variants make the re-application a no-op).
3. Back the database up (`./scripts/backup.sh`, or `pg_dump -Fc`).
4. Delete the orphan row in a transaction, guarded by version, name and checksum:
   `DELETE FROM schema_migrations WHERE version=15 AND name='0015_task_budget.sql'
   AND checksum='82f6068e…';`
5. Restart. The pending migrations then apply in order and the ledger matches the
   shipped files again.

The 2026-11-29 incident was exactly this: a local `0015_task_budget.sql` (checksum
`82f6068e…`, two `ADD COLUMN IF NOT EXISTS` on `tasks`) had been applied to the live
database before that work was rebased onto upstream and renumbered to
`0019_task_budget.sql`. Deleting that single orphan row let 0015–0019 apply: 0015–0017
created the chat-bridge tables and the fact-capture repair function, 0018–0019 were
no-ops over objects already present.

## 7. Activity outbox

The exploration activity feed must never lose an entry because one insert failed.
When `AppendActivity` fails, the entry is queued in `activity_outbox`
(`exploration_id`, `payload`, `attempts`, `last_error`, `cause`) and replayed by
`FlushActivityOutbox` (`db/activity_outbox.go:55`) in id order.

What to know when reading it:

- Each replay runs the activity insert and the outbox `DELETE` in **one
transaction**, so a crash cannot leave the entry stored and still queued
(duplicates are not possible).
- A row that still fails stays queued with `attempts` incremented, and the flush
moves on to the next row — one stuck entry never blocks the rest of the feed.
- After **5** failed attempts the row is **dropped** and logged:
  `ERROR [activity] outbox entry dropped outbox_id=… exploration_id=…`
  (`activityOutboxMaxAttempts`, `db/activity_outbox.go:12`). A payload that
  cannot be decoded is discarded silently instead.
- The outbox is per exploration, so a growing `activity_outbox` count means
  inserts are failing for that exploration. Check the table for `last_error`
  before assuming the feed is intact:

```bash
docker exec -i artex-postgres-1 sh -c 'PGPASSWORD="$POSTGRES_PASSWORD" psql -U "$POSTGRES_USER" -d "$POSTGRES_DB" \
  -c "SELECT exploration_id, count(*), max(attempts) FROM activity_outbox GROUP BY 1 ORDER BY 2 DESC"'
```

An `outbox entry dropped` log line means entries **were lost** — the feed is
incomplete for that exploration. It is a signal to fix the underlying insert
error (usually a constraint or a size limit on the payload), not a benign warning.

## 8. Side questions (`/btw`)

Side questions let the operator ask the agent a question mid-run, answered from an
immutable snapshot of the main context. Full behaviour is in `sidequestion/README.md`;
the operational facts are:

- **Limits:** one running request per parent session, at most four per service
  process, 120 s timeout per request. A side question runs on its own cancellation
  context and does not cancel, pause or alter the main agent or its tool calls.
- **Snapshots:** published at request start, on complete replies and at run
  terminal states, flushed every 250 ms. If a session has no snapshot yet, the main
  agent must run once before a side question can be answered — context is not
  rebuilt from UI activity records.
- **Output cap:** `ARTEX_BTW_MAX_OUTPUT_TOKENS` sets the answer budget and is read once at
  startup; values outside 256–32768 (or unparseable) are ignored and the built-in default applies.
- **Restart:** leftover `running` requests are marked `interrupted` on startup, with
  their partial answer and usage kept. They are **not** replayed; ask again.
- **Cancel/clear:** `POST /api/side-questions/{requestID}/cancel` stops the running
  request. Clearing deletes the side history but keeps the snapshot. Closing the
  panel or dropping SSE does not cancel the model request.
- **Archive/delete:** task archiving blocks new side requests, stops the main flow,
  then cancels and waits for side persistence; archives are v3 and still restore
  v1/v2 ones without side tables. Deleting the parent cascades to side data.
- Side answers never enter the main transcript, activity stream or task graph.
  Each request takes its credentials from the current model configuration at
  request time and keeps a non-sensitive identity digest, so rotating a key does
  not need a restart, but deleting or re-pointing the profile means the main agent
  must run once to refresh the snapshot before the next question.
