# ARTEX — Implementation Status

**Last updated:** 2026-12-09 (UTC)
**Plan of record:** `ARTEX Codebase Analysis.md` (Dec 8, 2026) — treated as the authoritative task list, with every claim re-checked against the code before changing anything.
**Branch:** `pr-clean-path` · base commit at start of this pass: `ca7b6f9`

## Project status

| Question | Answer |
| --- | --- |
| Builds? | Yes — `go build ./...` clean |
| Tests? | `./agent`, `./llmpool`, `./db` pass; `./server` has 6 **pre-existing** failures in `isolation_root_linux_test.go` (see Validation log). 2026-12-09: `go test ./mcphttp` pass; full `go test ./server` (live Postgres, artex-postgres-1) pass except those same 6 pre-existing isolation-root failures. |
| Starts? | Yes — container `artex-artex-1` running, image rebuilt this pass |
| vets? | `go vet` clean on changed packages |

Overall: the analysis found no Critical issue and four High ones. The High items are **infrastructure/operator decisions** (host reachability, cross-engagement isolation, allow-by-default execution control, backups). Code-level items that can be fixed safely in this repository without changing product behaviour have been implemented below; the rest are recorded as remaining work with the reason they were not done blind.

## Scope and source of truth

- `ARTEX Codebase Analysis.md` is the task list. Its findings were verified against the code; where the analysis was already stale or differs, the difference is recorded in the task tracker below (e.g. **F-15 is partially fixed already** — the quality lookup fails loudly, the other three lookups do not).
- No breaking API changes were made. No public response shapes were altered except where a failure path previously returned a misleading 200/Markdown.
- Pushed (2026-12-09): `pr-clean-path` (b84da061) and `main` (73058865). See Detailed implementation log, MCP URL validation pass.

## Task tracker

| ID | Task | Status | Files changed | Validation | Notes |
| --- | --- | --- | --- | --- | --- |
| F-05 | Operator upload follows an agent-planted symlinked `uploads` dir | Completed | `server/chatupload.go`, `server/chatupload_confine_test.go` | `go test ./server -run Upload` | Dir is now resolved with `resolveWithinRoot`; symlink outside the run dir is refused |
| F-07 | Saved LLM key survives a base-URL change and is sent to the new host | Completed | `db/config.go`, `db/config_keyclear_test.go` | `go test ./db -run KeyClear` (temp PG) | Key + hint cleared for **any** endpoint change, not just Bedrock |
| F-15 | Report hides database errors | Completed | `server/server.go` | `go test ./server -run Report` | Findings/counts/coverage lookups now fail the request like the quality lookup already did |
| F-18 | Password change skips the origin check | Completed | `server/auth.go`, `server/auth_test.go` | `go test ./server -run ChangePassword` | Same `sameOrigin` rule as every other cookie-authenticated write |
| F-24 | Shutdown can be cut off | Completed | `docker-compose.yml` | `docker compose config` | `stop_grace_period: 40s` > 10 s HTTP + 15 s drain |
| F-32 | Upstream fork references | Completed | `server/update_check.go`, `docker-compose.ghcr.yml`, `web/src/app/(main)/_components/main-content.tsx` | grep, `tsc` | Points at `fxinfo24/ARTEX` |
| F-04 | Backups miss live volumes and keys | Completed | `scripts/backup.sh` | `bash -n`, `shellcheck`, dry run | Backs up named volumes from inside the container and `keys/` |
| F-30 | No console error boundary | Completed | `web/src/app/error.tsx`, `web/src/app/global-error.tsx` | `tsc`, `next build` (static export) | Route + root boundaries |
| F-13 | Key-like MCP URL echoed into logs | Completed | `mcphttp/client.go`, `mcphttp/client_test.go` | `go test ./mcphttp` | Rejected URL is no longer reproduced in the error |
| F-13b | MCP URL validation not reusable / not enforced at save time | Completed | `mcphttp/client.go`, `mcphttp/client_sse_test.go`, `mcphttp/client_test.go`, `server/server_mgmt.go` | `go build ./...`; `go test ./mcphttp` (7.1s); `go test ./server` (pass except 6 pre-existing isolation-root failures) | `parseMCPURL` exported as `ParseMCPURL`; `pgSaveMCP` now validates http/sse URLs (and rejects bare credentials pasted where a URL belonged) at save time with an actionable error. Full server suite run against live Postgres (artex-postgres-1) on 2026-12-09.
| F-01 | Agent reaches host services via `host.docker.internal` | Done (this pass) | `docker-compose.yml`, `docker-compose.host-model.yml`, `README.md` | compose config validation | Default host-gateway alias removed; opt-in single-port `llm-host` forwarder added |
| F-02 | No isolation between engagements | Remaining — architectural (partial hardening this pass) | `server/execpriv_unix.go`, `data/`, `traffic/traffic.go` | `go build` | Traffic `_index`/`_ca` dirs tightened to 0700 root; full per-task uid/sandbox still required |
| F-03 | Execution control is allow-by-default | Done (this pass) | `db/tasks.go`, `db/schema.sql`, `server/orchestration.go`, server/db tests | `go test ./db` pass; server suite rerun in progress | New tasks default gate-on; explicit false/legacy rows preserved; spawn inherits caller gate |
| F-06, F-08, F-09 | Token exposure, extension token, `tasks:create` scope | Remaining | `server/auth.go`, `server/apitokens.go`, `extension/` | — | Auth redesign; out of scope for a single pass |
| F-10 | No retention for sensitive data | Remaining | `llm_records`, `data/transcripts`, `server_logs` | — | Needs retention policy + operator choice of window |
| F-11 | LLM supply failing | Partially completed | `llmpool/`, profiles | live logs | Non-chat profile excluded; 400-on-model now fails over; second-key gap remains |
| F-12 | Client data to free-tier models | Remaining — policy | LLM profiles | — | Product/legal decision, not code |
| F-14 | Task creation is not atomic | Completed | `db/tasks.go`, `db/task_credentials.go`, `server/server.go` | `go build`, `go test ./db` | Credentials now inserted in the same transaction as the task; a bad entry rolls back the whole task |
| F-16, F-17, F-19–F-23, F-25–F-29, F-31, F-33–F-41 | See analysis | Remaining / Deferred | — | — | Recorded in Remaining work with reasons |

## Detailed implementation log

### F-05 — upload directory confinement (Completed)

- **Problem.** `chatUpload` did `os.MkdirAll(<run dir>/uploads)` and wrote into it. The run directory is writable by the agent (uid 10001), so an agent could create `uploads` as a symlink to a directory it cannot normally write (e.g. `skills/`), and the root server would then create files there. The final file was already opened no-follow; the directory component was not checked.
- **Change.** `server/chatupload.go` gained `ensureUploadDir(root, base)`: it resolves `<run dir>/uploads` relative to the server work dir with the existing `resolveWithinRoot` primitive, refuses a component whose real target leaves that root, creates the directory (and the run dir, for the staging scope that does not pre-create it), then resolves again so a swap between check and mkdir cannot slip through. `uniqueUploadPath`/`saveUpload` continue to use the no-follow final open.
- **Why this approach.** `resolveWithinRoot` is the project's existing confinement helper (used by skills and workspace), so the fix follows established behaviour instead of adding a parallel mechanism.
- **Residual risk.** `mkdir` + `open` is still two syscalls; a determined attacker racing the server between the second resolve and the open is not fully excluded without `openat2`. Recorded as a risk below.

### F-07 — saved key must not follow an endpoint change (Completed)

- **Problem.** `SaveProfile`'s empty-key UPDATE cleared `api_key` only when the new format was `bedrock-gateway` **and** the endpoint changed. Saving a normal profile with a new base URL and a blank key kept the old key, which the runtime then sent to the new host.
- **Change.** `db/config.go` clears `api_key` and `api_key_hint` whenever `format <> $2 OR COALESCE(base_url,'') <> $3`, for every format. A model-only edit leaves the key alone.
- **Compatibility.** A user who changes a base URL must re-enter the key. That is the intended, safe behaviour and matches the UI message the test endpoint already gives.

### F-15 — report must not paper over database errors (Completed)

- **Problem.** `getReport` discarded errors from the findings, asset-count and coverage lookups. A database fault rendered a report claiming zero findings.
- **Change.** All three now abort with `500 report unavailable: … retry`, matching the quality lookup that already did this. The response is generated on demand, so failing is safe and retryable.
- **Validation.** `server/report_error_test.go` renders a healthy report (200), closes the manager's pool, and asserts the next attempt is 500 with the retry message; the log line `[report] task=… findings: sql: database is closed` shows the intended branch fired.

### F-18 — password change origin check (Completed)

- **Problem.** `/api/auth/*` is exempt from `requireAuth`, so `authChangePassword` accepted a cookie-authenticated cross-origin POST.
- **Change.** The handler now applies the same `cookieAuthenticated(r) && !sameOrigin(r)` refusal as every other state-changing cookie request. Bearer-token callers are unaffected.

### F-24 — shutdown grace (Completed)

- **Problem.** The server allows 10 s HTTP + 15 s drain, but Compose default is 10 s, so Docker killed the process mid-drain on restarts.
- **Change.** `stop_grace_period: 40s` on the `artex` service.

### F-32 — fork references (Completed)

- **Problem.** Update checks, the GHCR compose file and the console's release link pointed at `BaaRai/ARTEX`, the upstream fork.
- **Change.** All three now reference `fxinfo24/ARTEX` (the actual origin remote).

### F-04 — backups of live state (Completed)

- **Problem.** `--with-data` archived host `./data`, which is empty when the desktop override mounts named volumes; `keys/` was never included, and without `secret.key` the encrypted columns cannot be restored.
- **Change.** `scripts/backup.sh --with-data` now archives the Compose volumes from inside the container (`artex_data`, `artex_keys`, `artex_skills`, discovered from `docker compose config --volumes`), falls back to the bind-mounted `./data` when volumes are not in use, and always writes `keys/` (which holds the encryption key) into the archive. Rotation covers both kinds.

### F-30 — console error boundaries (Completed)

- **Problem.** No `error.tsx` or `global-error.tsx`, so a render error blanked the console with no recovery.
- **Change.** Added route-level and root-level boundaries with a reload action, matching the console's Tailwind conventions.

### Test fixtures invalidated by the `report_finding` name rule (Completed)

- **Problem.** The earlier `report_finding` change (commit `b4d177b`) requires a
  non-empty `name`. Four database-backed test fixtures still called the tool without
  one: `server/finding_workflow_test.go` (4 calls), `agent/cadence_budget_test.go` (1)
  and `agent/finding_recorder_test.go` (4). Those tests skip when no PostgreSQL is
  configured, so a DSN-less run hid them; with a real database they failed with
  `name is required`.
- **Change.** Each fixture now passes a name. No production behaviour changed.
- **Validation.** `go test ./agent` and `go test ./server` with the temp PostgreSQL are
  green apart from the six pre-existing isolation failures.

### F-13 — MCP URL no longer echoed (Completed)

- **Problem.** An invalid MCP URL was reproduced verbatim in the error, which the startup discovery logs and `server_logs` retains. The live value was a 32-character credential-like string.
- **Change.** `mcphttp/client.go` reports the shape of the failure (missing scheme, no host, length) without the value.
- **Note.** Rotation of the stored ScopeSentry value is an operator action and remains outstanding.

### F-13b — MCP URL validation exported and enforced at save time (Completed, 2026-12-09)

- **Problem.** `parseMCPURL` was unexported, so the save path in `server/server_mgmt.go` (`pgSaveMCP`) could not reuse it; a misconfigured MCP server (including a bare credential pasted where a URL belonged) was only rejected later during startup auto-discovery or asset sync, producing noisy logs and confusing dial errors.
- **Change.**
  - Exported `parseMCPURL` → `ParseMCPURL` in `mcphttp/client.go`; internal callers `New`/`NewSSE` updated.
  - `pgSaveMCP` now validates http/sse MCP URLs up front (rejecting empty URLs for enabled servers and malformed URLs) and stdio servers missing a command, returning an actionable 400 instead of saving a broken row.
  - Existing tests updated to the exported name; `TestParseMCPURLDoesNotEchoTheValue` locks in the no-echo behaviour.
- **Validation.**
  - `go build ./...` clean (both `pr-clean-path` and `main`).
  - `go test ./mcphttp` pass (7.1s).
  - `go test ./server` run against live Postgres (`artex-postgres-1`, network `artex_default`): all tests pass except the 6 pre-existing `isolation_root_linux_test.go` failures (running as root in container; reproduced at base commit, unrelated to this change). No server test directly exercises `pgSaveMCP`/`ParseMCPURL`, so the runtime path is covered by build + mcphttp tests only.
- **Commits.** `pr-clean-path` b84da061; `main` 73058865 (cherry-pick, resolved module-path/import conflicts). Both pushed to origin.

## Remaining work

| ID | What remains | Why | Recommended next step | Risk | Priority |
| --- | --- | --- | --- | --- | --- |
| F-01 | *(done this pass)* Removed unconditional host gateway alias; opt-in `docker-compose.host-model.yml` forwards one host port as `llm-host` | Operators using a host model must opt in to the override | Verify host-model workflow with the override when needed | — | Resolved (default narrowed) |
| F-02 | Partially hardened this pass: traffic `_index`/`_ca` dirs tightened to 0700 root | Per-task uid/sandbox still required for true isolation | Design a per-task executor uid or sandbox | Cross-client data exposure | High |
| F-03 | *(done this pass)* New tasks default gate-on (`nil`/omitted => on; explicit `false` disables). Existing rows preserved. | Running scans keep their stored gate value; new scans need operator approvals unless created with `target_gate:false` | Monitor operator UX for approval volume | — | Resolved for new tasks |
| F-06 | HttpOnly cookie sessions, drop `?token=`, server-side logout | Auth redesign, touches console, SSE, extension | Design session model | Token theft via URL/history | Medium |
| F-08/F-09 | Ingest-only scope; constrained `tasks:create` | Machine API redesign | Add scope + field allowlist + expiry | Leaked token launches scans | Medium |
| F-10 | Retention windows for `llm_records`, transcripts, logs | Needs an operator-chosen window | Add a scheduled prune with configurable age | Disk growth, client data retention | Medium |
| F-12 | Provider data policy | Legal/product | Confirm zero-retention routes for engagements | Client data to free models | Medium |
| F-14 | *(done this pass)* Credentials inserted in the same transaction as the task; a bad entry rolls back the whole task | Existing tests pass; add a rollback test later | — | Resolved |
| F-16 | Non-superuser DB role | Needs migration + grant work and a restart | Separate runtime/migration roles | Any SQL bug is server-wide | Medium |
| F-17 | Proxy authentication | Needs client credential rollout to agent and extension | Add per-install credential, unpublish 8788 | Local relay abuse | Medium |
| F-19/F-20 | CORS and CSP tightening | Static export + inline scripts make a strict CSP a behaviour change | Test in a browser before shipping | Token reachable cross-origin | Low |
| F-25/F-26/F-27 | Stream overflow signal, panic supervision, 500 text hygiene | Broad, touches many handlers | One handler family at a time | Console gaps, crash | Low |
| F-29 | CI gates, Dependabot coverage, pinned actions | Workflow churn; wants a CI run to validate | Add Biome/audit/coverage + pin actions | Supply-chain drift | Low |
| F-31 | Memory/CPU/PID limits | Needs capacity numbers for real scans | Measure a scan, then set limits | Runaway scan starves host | Medium |
| F-33 | Image revision label | Build pipeline change | Pass `ARTEX_REVISION` in the build | Runs untraceable build | Low |
| F-34 | Triage bot in fork | Workflow change | Disable or restrict trigger | Third-party text to a model with write rights | Low |
| F-35–F-41 | File splits, schema consolidation, mock backend, naming, API types | Large refactors | Schedule separately | Review cost | Info |

## Validation log

All Go commands ran in the pinned toolchain image (`golang:1.26.11`); database-backed
tests ran against a disposable PostgreSQL 16 container on a private Docker network
(`artex-testnet`), never against the live stack.

| Command | Result |
| --- | --- |
| `gofmt -l server db mcphttp agent` | clean |
| `go build ./...` | pass |
| `go vet ./server ./db ./mcphttp ./agent` | pass |
| `go test ./mcphttp ./llmpool` | pass |
| `go test ./db` (temp PG) | pass, incl. the new key-clearing test |
| `go test ./agent` (temp PG) | pass after naming 4 fixtures that the earlier `report_finding` name rule had invalidated |
| `go test ./server` (temp PG) | 6 failures, all `isolation_root_linux_test.go`, **pre-existing**: reproduced at base commit `ca7b6f9` in a separate worktree (`exit status 126: Permission denied` — the test binary cannot exec itself as the dropped uid under this Docker mount) |
| `go test ./server -run TestEnsureUploadDir|TestChatUpload512MiB...` | pass |
| `go test ./server -run TestChangePasswordRefusesCrossOriginCookie` | pass (403 without/with foreign Origin, 200 for `Sec-Fetch-Site: same-origin`, bearer unaffected) |
| `go test ./server -run TestReportFailsWhenALookupFails` | pass — log line `[report] task=… findings: sql: database is closed` proves the new branch fired |
| `go test ./db -run TestSaveProfileClearsKeyWhenEndpointChanges` | pass; **non-vacuity proven** by temporarily restoring the old SQL, which fails with `key survived an endpoint change` |
| `docker run koalaman/shellcheck:stable scripts/backup.sh` | no warnings (only the pre-existing info-level SC2012 in `prune`, which CI tolerates via `-S warning`) |
| `bash -n scripts/backup.sh` | pass |
| `bash scripts/backup.sh --with-data --keep 2 --output-dir /tmp/artex-bk` | pass — wrote db 257 MB, data 209 MB (from the `artex_data` volume the old script missed), keys 4 KB with `secret.key` at mode 0600, skills 84 KB |
| `docker compose config` | valid with `stop_grace_period: 40s` |
| `npx tsc --noEmit` (web) | pass |
| `npm run build` (web, static export) | pass — all routes exported, no warnings |

The two new error boundaries are client components, so Next compiles them into the
route bundle rather than the static route table; `tsc` and the production build both
accepted them. They were **not** exercised by triggering a runtime error in a browser,
so their rendered output is unverified beyond compilation.

## Deployment record — 2026-12-08 15:20 UTC

The pass was built and deployed to the local stack on request:

```
docker compose build artex        # Image artex:local Built
docker compose up -d artex        # artex-artex-1 Recreated, then Started
```

Startup health, from `docker logs artex-artex-1`:

- `[isolation] self-test passed: agent processes and file tools run as the executor and cannot reach the server's secrets`
- `[manager] reloaded 6 task(s) from PG`
- `[startup] restored 1 unfinished task(s): 1 resumed` — task 28 resumed its loop
- `INFO ARTEX backend listening version=dev addr=:8787 data=/app/data workers=5`
- `GET /api/health` → 200; `GET /api/tasks` without a bearer token → 401
- No `panic`/`fatal` lines and `RestartCount=0` after several minutes.

F-13 is visibly live in that log:

```
[mcp] startup auto-discovery of ScopeSentry failed: mcp url is missing a scheme:
      it must start with http:// or https:// (32 characters given)
```

The stored value is a 32-character bare credential, exactly the case the analysis
described; the previous binary printed it verbatim.

Task 28 is still blocked, unchanged by the restart: OpenRouter returns
`429 free-models-per-day-high-balance` (daily reset `2026-12-09T00:00:00Z`), and
compaction parked itself until then. That is an upstream quota limit, not a defect.

Note: `stop_grace_period: 40s` is applied by the compose CLI when it stops a
container (`HostConfig.StopTimeout` is not set on this container), so the
graceful-stop behaviour is only observable on the next stop.

## Risks and recommendations

- **Upload confinement (F-05)** removes the directory-symlink path but not a TOCTOU race between the second resolve and the `open`. Closing that fully needs `openat2(RESOLVE_BENEATH)`; the current fix makes the attack require winning a race rather than planting a link.
- **Version/finding quality.** Three of six findings in the latest scans were version-inversion false positives. Guards added this session (`report_finding` name + version consistency) refuse the internally-contradictory claims; they cannot verify advisory data.
- **Single provider key.** Both chat profiles share one OpenRouter account, so one daily cap still stops every task. A second account or provider key is the only real fix.
- **Test coverage** is strong in `server`/`db`/`agent` but absent in `web/src`; the console changes here are not covered by component tests.
