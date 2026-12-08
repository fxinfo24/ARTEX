# ARTEX Codebase Analysis

Dec 8, 2026 · @The Saint

## Executive Summary

ARTEX's console perimeter is well built; its weak side is what a running agent can reach once it reads hostile target content. No Critical issue was confirmed. Four High issues were.

- **F-01:** the agent's shell can open TCP connections to databases on your Mac through `host.docker.internal`.
- **F-02:** the agent user can read every task's transcripts, files and the traffic index.
- **F-03:** execution control is allow-by-default. Both running tasks (28, 29) have the target gate off and the AI judge is disabled.
- **F-04:** `scripts/backup.sh` does not back up your live data volume or encryption keys.

F-01 to F-03 combine into one prompt-injection chain. Treat it as Critical if any service on your Mac accepts weak or no authentication.

The "almost working" part is mostly model supply: the logs show the OpenRouter free daily quota exhausted and one profile pointing at a model that cannot chat (F-11).

**This analysis is not complete.** Under 10% of non-test source was read line by line. The rest was searched or only inventoried (see Repository Overview).

## Repository Overview

ARTEX is an autonomous penetration testing platform: a Go server with an embedded Next.js console, PostgreSQL, a SQLite traffic index and an intercepting proxy. The checkout is `fxinfo24/ARTEX` at `6a26427`, clean, with `BaaRai/ARTEX` as a comparison remote. It has 1,247 tracked files.

| Area | Non-test lines | Test lines |
| --- | --- | --- |
| `server/` | 40,497 | 37,218 |
| `db/` | 26,422 | 21,180 |
| `agent/` | 17,121 | 15,967 |
| `traffic/` (with hookvm, rewrite) | 12,360 | 11,638 |
| `intercept/` + `guard/` | 6,861 | 7,869 |
| Other Go packages | about 9,500 | about 10,000 |
| `web/src` (TSX only) | 48,597 | none in `src` |

### What was examined

| Depth | Files |
| --- | --- |
| Read in full or nearly | Compose files, `Dockerfile`, `start.sh`, `ci.yml`, `auth.go`, `apitokens.go`, `security_headers.go`, `webui_guard.go`, `sharedbrowser_guard.go`, `login_limit.go`, `workspace.go`, `chatupload.go`, `pathconfine.go`, `skill_zip.go`, isolation and env files, `web/src/lib/auth.ts`, `proxy.ts`, `next.config.mjs` |
| Targeted excerpts | `server.go`, `server_mgmt.go`, `guard.go`, `intercept.go`, `db/secrets.go`, `db/config.go`, `db/findings.go`, `traffic.go`, `api.ts`, `backup.sh`, bot and release workflows, extension |
| Search or inventory only | Most of `agent/`, `db/`, `traffic/`, `notify/`, `chatbridge/`, `archivestore/`, `evidence/`, `llmpool/`, `llmrec/`, `sidequestion/`, `report/`, `enrich/`, `egress/`, `mcphttp/`, React pages, test bodies |
| Not examined | `skills/`, `scripts/poc/`, benchmark scripts, `knowledge/data`, screenshots, `egress-guard` scripts, most of `docs/`, the external `norma` agent SDK |

Runtime checks were read-only: container inspection, logs, file permissions, TCP reachability as uid 10001, and SELECT queries. `npm audit` reported 0 vulnerabilities. Tests and `govulncheck` were not run. Nothing was modified.

## Architecture and Dependency Map

One root process (`artex`) hosts the API, UI, agent engine, scheduler and recording proxy. Agent shells drop to uid 10001.

| Component | Talks to | Trust boundary |
| --- | --- | --- |
| Browser console (static export, `server/webui`) | `/api/*` over HTTP and SSE | Bearer token, cookie or `?token=` |
| Chrome extension | `/api/traffic/ingest` | Full session token |
| API (`server/`) | `db/`, `agent/`, `traffic/` | Single admin, scoped machine tokens |
| Engine (`server/engine.go`) | planner, N workers, deadline coordinator per task | In-process goroutines |
| Agent tools (`agent/`, norma SDK) | shell, files, WebFetch, MCP, custom tools | `guard` and `intercept` hooks, uid drop |
| Proxy `:8788` (go-mitmproxy) | targets, SQLite index, blob store | No client credentials |
| PostgreSQL 16 | server only (SCRAM) | Compose network |
| External | LLM providers, MCP servers, S3, Telegram, notify webhooks, GitHub | Outbound from container, unrestricted on macOS |

Key Go dependencies: `Autumn-27/norma` v0.4.11 (the agent loop itself, third party and outside this review), `go-mitmproxy`, `pgx/v5`, `modernc.org/sqlite`, `golang-jwt/v5`, AWS SDK v2, `mvdan.cc/sh`. Frontend: Next 16, React 19, zustand, react-markdown.

**Strengths:** package boundaries are clear, the machine API is a separate router, and the container image bakes pinned tools so scans need no runtime downloads.

## End-to-End Execution Flows

### Startup

1. `start.sh` checks the database password variables and supervises `./artex` with backoff.
2. `cmd/artex/main.go` loads config, applies the uid drop and runs the isolation self-test (fail closed on Linux root).
3. The database opens, applies `schema.sql` and numbered migrations under an advisory lock, then initialises AES-GCM secrets.
4. The proxy starts, LLM profiles and circuit-breaker state load, and unfinished tasks resume automatically.

### First login

With no password set, a 128-bit setup token is printed to stderr. `/api/auth/init` stores a bcrypt hash and returns a 7-day HS256 JWT. The browser keeps it in `localStorage` and a cookie.

### Task run

1. `POST /api/tasks` (`server.go:1920`) validates profiles, goal, source tasks, companies and intercept rules.
2. `CreateTaskWithOptions` writes the task, then credentials are upserted, then `launchTask` starts goroutines.
3. The planner writes intents into the exploration graph. Workers claim them with a lease and heartbeat.
4. Each tool call passes `guard.preToolUse`: persistence rules, user rules, optional judge, target gate, human approval.
5. Output returns to the model inside an untrusted-data boundary. Facts, assets and findings are written to PostgreSQL.
6. Activity fans out through `Broadcaster` to SSE clients. Notifications go through an outbox.

### Traffic capture

Agent HTTP goes through `:8788`, which decrypts TLS with a local CA, applies rewrite rules and hooks, and stores an index in SQLite and bodies as blobs. The extension and HAR import add external traffic. Findings can bind exchanges as encrypted evidence snapshots.

### Approval

An `ask` decision inserts `intercept_pending`, emits an activity and blocks the goroutine on a channel. `Decide` records approver and address, then releases it. The live database holds one pending approval.

### Report and export

`GET /api/report` renders Markdown from findings, quality rows and coverage. Findings export supports CSV (formula cells neutralised) and JSON.

## Module-by-Module Analysis

Depth varies by module; "light" means searched or inventoried, so absence of findings there proves nothing.

| Module | Role | Assessment | Depth |
| --- | --- | --- | --- |
| `server/auth*`, `apitokens`, `login_limit` | Sessions, CSRF, tokens | Sound design; F-06, F-18 | Full |
| `server/workspace`, `chatupload`, `pathconfine` | File access | Good confinement; one gap, F-05 | Full |
| `server/execpriv*`, `isolation*` | uid drop and self-test | Working live; read scope too wide, F-02 | Partial |
| `server/server*.go` | Routes and handlers | Oversized; F-14, F-15 | Excerpts |
| `server/engine`, `scheduler`, `manager` | Task runtime, triggers | In-memory coordination | Light |
| `guard/`, `intercept/` | Tool-call policy | Fails closed on unreadable rules; permissive defaults, F-03 | Partial |
| `db/` | Persistence, secrets | Strong encryption; superuser role, F-16 | Excerpts |
| `agent/` | Prompts, tools | File tools confined to run dir; Bash is not | Light |
| `traffic/` | MITM proxy and index | CA key restricted to 0600; F-17 | Excerpts |
| `notify/` | Webhooks | Has private-address checks (`notify/http.go:67`) | Light |
| `chatbridge/` | Telegram control | Chat and user allowlists (`router.go:114-123`) | Light |
| `mcphttp/` | MCP client | Redirect policy; optional TLS skip | Light |
| `llmpool/`, `llmrec/` | Failover, call ledger | Breaker state persists; records grow, F-10 | Light |
| `archivestore/`, `evidence/`, `report/`, `enrich/`, `sidequestion/`, `knowledge/` | Archival, evidence, reporting | Not assessed | Inventory |
| `web/` | Console | Markdown renders without raw HTML; token handling, F-06 | Partial |
| `extension/` | Capture | Over-privileged credential, F-08 | Partial |

## Data Flow and Persistence

Data enters through the console API, uploads, HAR import, extension ingest, the proxy, MCP and ScopeSentry sync, chat bridge messages and LLM responses.

| Store | Contents | Protection |
| --- | --- | --- |
| PostgreSQL (429 MB) | 58 tables: tasks, exploration graph, assets, findings, approvals, LLM ledger, logs | Password; selected columns AES-GCM |
| `data/traffic/_index` | SQLite traffic index | Readable by agent uid (F-02) |
| `data/traffic/_blobs`, `data/evidence` | Bodies and evidence | Root only |
| `data/tasks`, `sessions`, `spill`, `transcripts` | Agent files and transcripts | World-readable in container |
| `keys/` | `jwt.key`, `secret.key` | Root only, 0600 |

**Schema.** `db/schema.sql` declares 107 indexes and 66 foreign-key references. Core chain: `tasks` to `explorations` to nodes, edges and anchors; `findings` mirrors finding nodes; `finding_traffic_bindings` links evidence. Schema evolves two ways: idempotent `ALTER TABLE` in `schema.sql` (118 occurrences) and 20 checksummed files in `db/migrations`.

**Secrets at rest** (`db/secrets.go`): per-column additional data, startup key check and plaintext backfill. All 3 live LLM keys are sealed. Not covered: `mcp_servers.url`, `llm_records`, transcripts and the traffic index.

**Validation.** Request bodies are capped at 32 MiB globally and 512 MiB for multipart. SQL values are parameterised; the string concatenation seen builds column lists and fixed ordering. `setFindingCol` (`db/findings.go:947`) interpolates a column name and documents constant-only use. Not every query was reviewed.

**State and caching.** The server caches compiled intercept rules and holds approval channels, rate limits and subscribers in memory. The console uses zustand, local storage and polling.

**Files and external resources.** Uploads land under task or session directories. Skill ZIPs are limited to 20 MB compressed, 100 MB expanded and 4,000 entries. Task archives can go to S3.

## API and Integration Analysis

The API is a single `net/http` mux with about 290 routes, mostly in `server.go:864-1191`, JSON errors as `{"error": ...}` and no version prefix or published schema found.

Design inconsistencies: some handlers use `decode()` and others `json.NewDecoder` directly; `GET /api/exploration/findings` returns a bare array without pagination parameters and an object with them; `POST /api/gc` is a stub returning `removed: 0`; connection tests report failure with HTTP 200 and `ok: false`.

### F-11 · LLM supply is failing at runtime

**Medium · Confirmed** · live logs, `llmpool/`

**Evidence:** repeated 429 `free-models-per-day` errors, and 400 errors because `perplexity/pplx-decider-v1.3:free` is a decisions model. Planner and compaction calls failed for tasks 28 and 29.

**Why and impact:** tasks show as running while they cannot plan. **Remediation:** remove the non-chat profile, add a paid or local fallback, check model capability when a profile is saved, and surface a "stalled: no provider" task state.

### F-12 · Engagement data goes to free-tier models

**Medium · Likely, verify provider terms** · LLM profiles

**Evidence:** logs show `:free` models on OpenRouter. Prompts carry target data and tool output.

**Impact:** client data may be retained or used for training, depending on provider policy. **Remediation:** confirm data policy per model, require zero-retention routes for real engagements, or use local models.

### F-13 · A key-like value sits in the MCP URL field and in logs

**Medium · Confirmed** · `server/mcpdiscover.go`, `mcp_servers.url`

**Evidence:** the ScopeSentry URL is a 32-character string with no scheme. The startup error printed it verbatim.

**Impact:** if it is an API key, it is stored unencrypted and exposed in container logs, and probably in `server_logs`. **Remediation:** rotate it, fix the entry, validate URLs on save and redact rejected values.

## Authentication and Authorization

The model is one fixed user, `ARTEX`, with full rights, plus scoped machine tokens. There are no roles or MFA.

**Done well:** 12-character minimum and bcrypt; one-time setup token kept out of the persisted log; password change revokes older sessions; per-IP login backoff with trusted-proxy handling; same-origin check for cookie-authenticated writes; hashed API tokens routed through a deny-by-default mux; sessions re-checked during SSE streams.

### F-06 · Session token is exposed in several places

**Medium · Confirmed** · `server/auth.go:282-290`, `web/src/lib/api.ts` (`sseUrl`), `web/src/lib/auth.ts` (`setToken`)

**Evidence:** any request may authenticate with `?token=`. The token is kept in `localStorage` and a script-readable cookie without `Secure`. There is no server-side logout; TTL is 7 days.

**Impact:** leakage through URLs, history, proxy logs or any script injection gives full control. **Remediation:** server-set HttpOnly cookie for the console and streams, drop query tokens, add server-side revocation and a shorter lifetime.

### F-09 · `tasks:create` is a very powerful machine scope

**Medium · Confirmed** · `server/apitokens.go:182`, `server.go:1920`

**Evidence:** the machine route calls the same `createTask`, which accepts goal, credentials, LLM chain and `TargetGate` (off if omitted). Two API tokens exist.

**Impact:** a leaked automation token can launch autonomous offensive runs against any host. **Remediation:** force the target gate and a scope allowlist for machine-created tasks, restrict accepted fields, and add expiry.

### F-18 · Password change skips the origin check

**Low · Confirmed** · `server/auth.go:346, 543-550`

**Evidence:** all `/api/auth/` paths bypass `requireAuth`, where the CSRF check lives. The handler accepts the cookie.

**Impact:** limited, since the old password is required and the cookie is `SameSite=Lax`. **Remediation:** apply the same origin check inside this handler.

## Security Review

The main threat is not an anonymous web attacker: ports bind to loopback. It is hostile content from a target steering an agent that has a shell.

### F-01 · Agent can reach services on your Mac

**High · Confirmed** · `docker-compose.yml:37` (`extra_hosts`), `docker-compose.egress.yml`

**Evidence:** as uid 10001, TCP connects to `host.docker.internal:5432` and `:5434` succeeded. 5432 is published on loopback only. The egress guard is Linux-only and not running.

**Why and impact:** an injected or mistaken command can attack other projects' databases and any local service, and can send data anywhere. Authentication to those services was not tested. **Remediation:** remove the host alias unless a local model needs it, and then allow only that port. Run ARTEX in a dedicated VM or enforce egress at the network layer.

### F-02 · No isolation between engagements

**High · Confirmed** · `server/execpriv_unix.go` (`makeRunDir`, `makeSpillDir`), `data/` permissions

**Evidence:** as uid 10001, transcripts, `traffic/_index/index.sqlite`, `tasks/`, `sessions/` and `spill/` are readable. All tasks share one uid and one home.

**Impact:** an agent working on target A can read client B's requests, tokens and findings, and leak them. Shared `exec-home` also allows persistence between tasks. **Remediation:** per-task uid or sandbox, 0700 directories, serve traffic search only through a scoped server API.

### F-03 · Execution control is allow-by-default

**High · Confirmed** · `db/tasks.go:289`, `intercept/intercept.go:512`, `guard/guard.go:176-229`

**Evidence:** the target gate is off unless requested; running tasks 28 and 29 have it off. The judge defaults to disabled and is not configured. 22 enabled rules are all `ask`, none `deny`. An unmatched call runs.

**Impact:** any command that avoids the patterns executes against any host without review. Pattern matching on shell text cannot be exhaustive. **Remediation:** default the target gate on, require explicit scope per engagement, enable the judge with fail-to-ask, and enforce scope at the network layer as the real boundary.

### F-05 · Operator upload follows an agent-planted symlink

**Medium · Confirmed in code, not exploited** · `server/chatupload.go:78-137`, `server/workspace.go:343-376`

**Evidence:** the task upload goes to `tasks/<id>/main/uploads`. `main/` is group-writable by the agent. `MkdirAll` follows a symlinked `uploads`, and only the final file is opened no-follow. `ask_operator.go:224-232` already guards the equivalent path.

**Impact:** the root server writes your file into a directory the agent chose, such as skills. Existing files are not overwritten. **Remediation:** apply the same confinement as the ask-operator path to every upload, using directory-relative opens.

### F-07 · A saved LLM key can be redirected

**Medium · Confirmed in code** · `db/config.go:233`, `server.go:1815-1820, 1865`

**Evidence:** the test and model-list endpoints withhold a stored key from a different endpoint. Saving a non-Bedrock profile with a new base URL and empty key keeps the old key, which then goes to the new URL.

**Impact:** a stolen session can extract provider keys the UI otherwise masks. **Remediation:** clear the key on any endpoint change, as Bedrock already does.

### F-08 · Extension holds an all-powerful token

**Medium · Confirmed** · `extension/background.js:39, 150-152`, `apitokens.go:175-195`, `manifest.json`

**Evidence:** ingest has no machine scope, so the extension needs your session token, persisted in `chrome.storage.local`. It requests `debugger` and all URLs.

**Impact:** compromise of that browser profile gives console control. **Remediation:** add an ingest-only scope and require HTTPS or loopback for the server URL.

### F-17 · Recording proxy trusts any client and any upstream certificate

**Medium · Confirmed** · `traffic/traffic.go:339-376`, compose port 8788

**Evidence:** no client credential and `SslInsecure: true`. A host that cannot be intercepted is later tunnelled.

**Impact:** local processes can use it as a relay. Package downloads or other trusted requests through it can be intercepted upstream. **Remediation:** stop publishing 8788 unless needed, require a proxy credential, and verify certificates for non-target hosts.

### Lower-severity items

| ID | Severity and status | Location | Behaviour and evidence | Impact | Remediation |
| --- | --- | --- | --- | --- | --- |
| F-19 | Low, confirmed | `server.go:4843-4853` | `Access-Control-Allow-Origin: *` on all API routes | A leaked query token works from any origin | Remove or restrict to the console origin |
| F-20 | Low, confirmed | `security_headers.go:22-23` | CSP sets only `frame-ancestors` | No second line against injection while tokens are script-readable | Add a restrictive script and connect policy |
| F-21 | Low, confirmed | `secrets.env` use in compose | The Postgres container receives `OPENAI_API_KEY` | Key exposed to a service that never needs it | Split secrets per service |
| F-22 | Low, likely | `workspace.go:197-224` | Path is resolved, then written by name in agent-writable trees | A timed symlink swap could redirect a root write | Use directory-relative, no-follow writes |
| F-23 | Low, confirmed | `mcphttp/client.go:186, 215`; `enrich.go:106` | TLS verification can be or is disabled | MCP credentials exposed to interception when enabled | Keep off by default; warn in UI |

**Handled correctly:** environment allowlist for agent processes, agent denied `keys/`, evidence and the CA key, CSV formula neutralisation, ZIP limits, Markdown without raw HTML, non-executor secrets withheld by the isolation self-test.

## Performance and Scalability

ARTEX is a single-instance system and fits that use today. No load test or profiling was run.

### F-10 · Sensitive data grows without retention

**Medium · Confirmed for the tables checked** · `llm_records`, `data/transcripts`, `server_logs`

**Evidence:** `llm_records` is 349 MB of a 429 MB database (7,763 rows). `data/` is 611 MB. Deletes found are per task, intent or manual; no age-based pruning was found for these. LLM recording and traffic capture are on.

**Impact:** disk growth, slower backups and a growing store of client data. **Remediation:** define retention by age and size, allow redaction, and default full-body recording off.

### Other observations

| Observation | Evidence | Effect |
| --- | --- | --- |
| In-memory coordination | approval channels, `Broadcaster`, login limiter | A second replica would not work |
| Database pool of 32 | `db/db.go:43`; server limit 100 | Adequate now; long approvals do not hold a connection in `HandleAsk` |
| Per-task goroutine set | `engine.go:847-867`, default 3 workers (5 live) | Load scales with running tasks |
| Unpaginated paths | findings bare array; report capped at 1,000 | Slow or silently truncated at scale |
| Image size 8.47 GB | `docker image inspect` | Slow builds and transfers |
| Large React pages | `tasks/page.tsx` 3,689 lines | Likely render cost, not measured |

Provider pacing, refusal windows and persisted circuit breakers are good design for rate-limited models.

## Reliability and Error Handling

**Strengths:** supervised restart with backoff, graceful shutdown, task resume, intent leases, activity outbox, advisory-locked migrations, and a store that denies tools when rules cannot be read.

### F-14 · Task creation is not atomic

**Medium · Confirmed** · `server.go:1980-2020`

**Evidence:** the task row is committed before credentials are saved. A bad credential returns 400 and `launchTask` never runs.

**Impact:** the caller sees failure but an unlaunched task exists, and retries duplicate it. **Remediation:** validate credentials first or commit everything in one transaction.

### F-15 · Report generation hides database errors

**Medium · Confirmed** · `server.go`, `getReport`

**Evidence:** findings, asset counts and coverage errors are discarded, although the same function fails loudly for quality rows.

**Impact:** a client report can claim zero findings during a database fault. **Remediation:** fail the request on any lookup error and flag truncation.

### F-24 · Shutdown can be cut off

**Medium · Confirmed in config** · `cmd/artex/main.go:253-260`, `docker-compose.yml`

**Evidence:** the server allows 10 s for HTTP plus 15 s to drain. Compose sets no `stop_grace_period`, so Docker kills after 10 s by default.

**Impact:** interrupted task writes on every restart under load. **Remediation:** set a grace period above the total drain time.

### F-25 · Live activity stream can lose events

**Low · Confirmed in code** · `server/broadcast.go` (`Publish`), `server.go` (`streamActivity`)

**Evidence:** a full 256-slot buffer drops events silently, and the live loop then advances its cursor past them without reconnecting.

**Impact:** gaps in the console until reload. **Remediation:** signal overflow and replay from the database.

### F-26 · Background panics may take down the process

**Low · Likely** · `server/`, `agent/`

**Evidence:** about 32 goroutine launches and `recover()` in only five files. Not every path was traced.

**Remediation:** a common supervised-goroutine wrapper.

### Error and logging hygiene

**F-27 · Low · Confirmed:** many 500 responses return raw `err.Error()` (for example `auth.go:521`, `apitokens.go:211`), exposing internals to any authenticated caller. Return stable messages and log detail.

**F-28 · Low · Confirmed:** the startup snapshot reports `noise_profile: off`, then the log activates `aggressive` from the database. Log the effective value. Check that `aggressive` is what you intend.

Monitoring consists of `/api/health`, `/api/ready`, logs and in-app notifications. No metrics or tracing export was found. No notification channels are configured, so failures such as F-11 reach nobody.

## Testing and Quality

Backend testing is a real strength: Go test code is nearly as large as the source. Tests were not run here and no coverage figure exists, so quality of assertions is unverified.

**CI runs** gofmt, build, vet, tests with PostgreSQL, a race pass, govulncheck, shellcheck, TypeScript checks, six Node test scripts, a static build, Python tests and mutation checks. GitHub run status was not available (`gh` is not installed).

### F-29 · Quality gate gaps

**Low · Confirmed** · `.github/workflows/`, `.github/dependabot.yml`

**Evidence:** no Biome lint, npm audit or coverage step; Dependabot covers Docker only; several actions use mutable tags such as `actions/checkout@v4`, including in release; `go-stable` is advisory; tests contain 78 `t.Skip` calls.

**Impact:** dependency drift and supply-chain exposure in release builds. **Remediation:** add the missing gates, Dependabot for Go, npm and actions, and pin actions by commit.

### Missing test cases

- Task chat upload with a symlinked `uploads` directory (F-05).
- Key clearing when a non-Bedrock endpoint changes (F-07).
- Task creation with an invalid credential (F-14).
- Report behaviour on query failure (F-15).
- Executor read access across tasks (F-02) and network reach (F-01).
- Component, end-to-end and accessibility tests for the console; none found in `web/src`.

### Accessibility and usability

Static search only, no browser audit. Signals are decent: 177 `aria-label` uses, no `<img>` without `alt`, only two clickable non-button elements, `lang` follows the locale.

**F-30 · Low · Confirmed:** no `error.tsx` or `global-error.tsx` under `web/src/app`, so a render error has no recovery screen. Add route-level error boundaries. Keyboard flow, contrast and screen-reader behaviour remain unverified.

## Build, Deployment, and Operations

**Strengths:** digest-pinned base images, checksum-pinned tools, setuid bits stripped, `no-new-privileges`, loopback ports, release SBOM and provenance, and a `docker-compose.override.yml` that keeps isolation working on Docker Desktop (self-test passed).

### F-04 · Backups miss the live state

**High · Confirmed** · `scripts/backup.sh:64-83`, `docker-compose.override.yml`

**Evidence:** `--with-data` archives the host `./data`, which holds 0 files. Live data is in the `artex_data` volume. The script never includes `keys/` or skills. One manual state archive from 26 November does contain both keys.

**Impact:** a backup looks successful but loses evidence, and without `secret.key` the encrypted database fields cannot be restored. **Remediation:** back up the named volumes from inside the container, include keys with encryption, and run a restore drill. Do not run `docker compose down -v` until this is fixed.

### F-31 · Container has no resource limits and the server runs as root

**Medium · Confirmed** · `docker-compose.yml`, `docker inspect`

**Evidence:** no memory, CPU or PID limit; default capabilities; `artex` runs as root.

**Impact:** a runaway scan or fork bomb can starve your Mac; a server compromise is root in the container. **Remediation:** set limits, drop unneeded capabilities, and separate the privileged helper from the API process.

### F-32 · Fork still points at upstream

**Medium · Confirmed** · `server/update_check.go:18`, `docker-compose.ghcr.yml:35`, `web/src/app/(main)/_components/main-content.tsx:37`

**Evidence:** update checks, release links and the prebuilt image reference `BaaRai/ARTEX`.

**Impact:** using the GHCR file runs someone else's `latest` image with your keys. **Remediation:** repoint to your repository and pin by digest.

### F-33 · Running build cannot be traced to a commit

**Low · Confirmed** · image labels

**Evidence:** version `dev`, empty revision. The image was built about 4 minutes before the HEAD commit timestamp.

**Impact:** unclear whether the running code equals `6a26427`. **Remediation:** pass version and revision at build time and rebuild.

**F-34 · Low · Confirmed:** `.github/workflows/bot.yml` sends issue and PR text from any visitor to a model with issue-write rights, and its maintainer exclusion names `BaaRai`. Disable it in your fork or restrict who triggers it.

## Technical Debt and Maintainability

The code is heavily commented and tested, but a few very large files concentrate risk.

### F-16 · Application connects as database superuser

**Medium · Confirmed** · compose `POSTGRES_USER`, `pg_roles`

**Evidence:** role `artex` has `rolsuper = true`.

**Impact:** any SQL injection or credential leak becomes full control of the database server. **Remediation:** a non-superuser runtime role, with a separate migration role.

### Informational debt

| ID | Item | Evidence | Why it matters and approach |
| --- | --- | --- | --- |
| F-35 | Oversized files | `server.go` 5,041, `server_mgmt.go` 3,064, `tools.go` 2,919, `traffic.go` 2,831, `tasks/page.tsx` 3,689 lines | Slow review; split by domain |
| F-36 | Two schema mechanisms | `schema.sql` plus `db/migrations` | Drift risk; move to migrations only |
| F-37 | Dead or stub endpoint | `POST /api/gc` | Misleads callers; remove or implement |
| F-38 | Hand-kept mock backend | `web/src/lib/mock`, about 6,800 lines | Drifts from the API; generate from a schema |
| F-39 | Legacy naming | `AUTOPENTEST_API` in `next.config.mjs` | Confusing configuration; unify under `ARTEX_` |
| F-40 | No API contract | hand-written `web/src/lib/types.ts` | Type drift; generate types from one source |
| F-41 | Dev server accepts any origin | `next.config.mjs` `allowedDevOrigins` | LAN exposure during development only; narrow it |

Few `TODO` markers or TypeScript escapes were found. A systematic duplication analysis was not done.

## Findings by Severity

No Critical findings were confirmed. Full evidence for each ID is in the section named.

| Severity | ID | Finding | Status | Section |
| --- | --- | --- | --- | --- |
| High | F-01 | Agent reaches host services | Confirmed | Security |
| High | F-02 | No isolation between engagements | Confirmed | Security |
| High | F-03 | Allow-by-default execution control | Confirmed | Security |
| High | F-04 | Backups miss data and keys | Confirmed | Operations |
| Medium | F-05 | Upload follows agent symlink | Confirmed in code | Security |
| Medium | F-06 | Session token exposure | Confirmed | Auth |
| Medium | F-07 | Saved LLM key redirectable | Confirmed in code | Security |
| Medium | F-08 | Extension needs admin token | Confirmed | Security |
| Medium | F-09 | Powerful `tasks:create` scope | Confirmed | Auth |
| Medium | F-10 | No retention of sensitive data | Confirmed | Performance |
| Medium | F-11 | LLM supply failing | Confirmed | API |
| Medium | F-12 | Client data to free models | Likely | API |
| Medium | F-13 | Key-like value in URL and logs | Confirmed | API |
| Medium | F-14 | Non-atomic task creation | Confirmed | Reliability |
| Medium | F-15 | Report hides errors | Confirmed | Reliability |
| Medium | F-16 | Superuser database role | Confirmed | Debt |
| Medium | F-17 | Open, non-verifying proxy | Confirmed | Security |
| Medium | F-24 | Shutdown grace too short | Confirmed in config | Reliability |
| Medium | F-31 | No limits, root server | Confirmed | Operations |
| Medium | F-32 | Upstream references | Confirmed | Operations |
| Low | F-18 to F-23 | Origin check, CORS, CSP, secret sharing, write race, TLS options | F-22 likely, rest confirmed | Auth, Security |
| Low | F-25 to F-30 | Stream gaps, panics, error text, noise logging, CI gaps, error boundaries | F-26 likely, rest confirmed | Reliability, Testing |
| Low | F-33, F-34 | Untraceable build, triage bot | Confirmed | Operations |
| Informational | F-35 to F-41 | Maintainability items | Confirmed | Debt |

## Recommended Priorities

1. **Today, configuration only:** turn the target gate on for tasks 28 and 29, enable the judge, rotate the value from F-13, drop the non-chat model profile, and back up the volumes and keys by hand.
2. **This week, contain the agent:** remove host access (F-01), fix the backup script (F-04), add resource limits and a stop grace period (F-31, F-24).
3. **Before any real client engagement:** per-task isolation (F-02), network-enforced scope (F-03), a data policy for model providers and retention (F-12, F-10).
4. **Next sprint, small code fixes:** F-05, F-07, F-14, F-15, each with the missing test.
5. **Hardening:** token handling and scopes (F-06, F-08, F-09), database role, proxy, upstream references.
6. **Ongoing:** CI gates, error boundaries, file splitting.

Until step 3 is done, run one engagement per instance and keep other projects' databases stopped or strongly authenticated.

## Questions and Required Verification

### Questions for you

- Will ARTEX stay a single-operator tool on loopback, or be exposed to a team or customers? Ratings here assume the former; exposure raises F-06, F-09 and the missing roles and MFA.
- Is the 32-character ScopeSentry value a live credential?
- Is `host.docker.internal` needed for a local model?

### Still to verify

- Whether services on 5432 and 5434 accept weak credentials from the container.
- A controlled reproduction of F-05 and F-07 on a disposable instance.
- Data retention terms for each configured model.
- Test suite results, `govulncheck`, and GitHub CI status.
- A second review pass of what was only searched: agent prompts and tools, target-gate parsing and DNS pinning, tamper-hook VM sandbox, archive restore path handling, notification and MCP request forgery, chat bridge commands, S3 handling, side questions, bundled skills and the `norma` SDK.

The tamper-hook VM, the target gate and archive restore are the highest-value areas for that pass, because each processes untrusted input with elevated rights.
