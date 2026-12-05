# LLM profile rate and retry fields

A profile is one endpoint + key + model (`llm_profiles`). Besides the obvious connection
fields it carries two groups of knobs that are easy to miss: how fast ARTEX may call it, and
how it behaves when a call fails. Both are per profile, both fall back to a global default,
and only the rate ones appear in the UI — so this page is the reference for what is stored.

## 1. Format `rate_per_second` / `rate_per_minute`

| Column | Meaning | `0` |
| --- | --- | --- |
| `rate_per_second` | Cap on requests per second across **all** agents sharing this profile config | Not capped per second |
| `rate_per_minute` | Cap on requests per minute across all agents sharing it | Not capped per minute |

They map to the provider library's rate limiter (`agent.Config.RatePerSecond` /
`RatePerMinute` → `llm.Config.RateLimit`, `agent/provider.go:437`), and `rate_per_minute` does a
second job: it is the **declared cadence** the call pacer seeds itself from
(`server/llm_pace.go:509`). If you leave it at `0`, the pacing default depends on the model:

- model name ends in `:free` → the provider's documented free-tier allowance (**20 requests/minute**,
  spacing calls ~3.15 s apart);
- otherwise → calls are not paced.

Pacing state is keyed per **credential** (host + key hash), not per profile row, because the quota
belongs to the key: two profiles saved with the same key share one schedule. The second mechanism
is not redundant with the first: the library limiter enforces the rate inside the request path,
while the pacer is what survives a restart, waits out a per-minute refusal, learns the cadence from
a refusal, and logs what it is doing. See the README's "Multi-provider workers" section for the
refusal behaviour, and `docs/compaction.md` §8 for how a long refusal parks background work.

## 2. The five retry layers

`attempts` semantics are the same everywhere: **`0` = use the built-in default, `-1` = disable this
layer, `>0` = that many attempts** (there is no "zero attempts" value — that is what `-1` is for).
`interval_ms`: **`0` = keep the layer's own backoff ladder, `>0` = use this fixed interval**.
Values are clamped to attempts `[-1, 20]` and interval `[0, 1h]` (`db/llmretry.go:52-53`).

| Layer | What triggers it | Built-in default | Where the knob lives |
| --- | --- | --- | --- |
| **Connect** | Connection reset / timeout / 429 / 5xx **before** the stream starts | 3 attempts, exponential 0.5 s → capped 8 s | `retry_connect_attempts`, `retry_connect_interval_ms`; global `connect` |
| **Empty response** | Request completed with no content block (openai format only) | 2 attempts, exponential 0.5 s → capped 8 s | `retry_empty_attempts`, `retry_empty_interval_ms`; global `empty` |
| **Same-provider safe window** | Stream broke or was refused **before any output reached the caller** | 2 attempts, exponential 0.5 s → capped 4 s | `retry_stream_attempts`, `retry_stream_interval_ms`; global `stream` |
| **Circuit breaker** | Consecutive transient failures on one profile during rotation | 3 failures, cool-down ladder 1 / 5 / 30 min (`-1` = never trip on transient) | Global only, `breaker` |
| **Intent re-run** | Worker ends a whole intent with `model_error` | 2 reruns, fixed 3 s (`server/engine.go:72`) | Global only, `intent` |

Precedence is field by field: a profile's override, then the global policy, then the built-in
default (`RetryRule.Or` + `resolveRetry`, `server/llmretry.go:31`). A profile that only pins an
interval still inherits the global count.

### Connect retries are executed by the pacer, not the library

The provider library is built with its own connect ladder **off**
(`cfg.Retry.ConnectAttempts = -1`, `server/llm_pace.go:521`) and the pacer wrapper replays instead,
using the same numbers (`paceRetryFromConfig`, `server/llm_pace.go:374`). Two consequences worth
knowing:

- `retry_connect_attempts` still fully controls how many connect attempts happen — the count is
  just owned by code that can space the replay, learn the rate limit from the failure, and log it.
- `-1` disables the replay ladder; `0` means 3; the exponential ladder is 0.5 s, 1 s, 2 s, … capped
  at 8 s, and a positive `retry_connect_interval_ms` replaces it with that fixed wait.

## 3. Where to change them

| Surface | Rate fields | Retry fields |
| --- | --- | --- |
| UI **System → LLM** | Yes (`{rps}/s · {rpm}/min`) | No |
| `POST/PUT` profile API | `rate_per_second`, `rate_per_minute` | Nested `retry: {connect:{attempts,interval_ms}, empty:{…}, stream:{…}}` (`server/dto.go:673`); stored flat as the six `retry_*` columns |
| Global policy | — | `GET` / `POST /api/llm/retry-policy`, one JSON value in `settings['llm_retry_policy']` (`db/llmretry.go:14`) |

## 4. Retry layers that are not per profile

The breaker and the intent re-run are process-wide: there is one breaker registry and one engine,
so they live only in the global policy. Changing `breaker` takes effect immediately without
restarting (`applyRetryPolicy` pushes it into the registry), while the per-request layers resolve
when a profile's provider is built.

## 5. How to observe it

- `llm_usage` — one row per call with `started_at`, `latency_ms`, `status`, `profile_name`; a
  replay shows up as its own row, so a retry storm is visible as a count, not a guess.
- Logs — `[llm-pace] <host>/<keyhash>: pacing at N requests/minute (source), spacing calls X apart`
  once per budget, and `task … non-streaming call failed, retrying on the same provider after … (n/N)`
  for each replay.
- Tests — `server/llm_pace_test.go` covers the replay ladder, the paced wait and the "a daily refusal
  is not replayed" rule; `db/llmretry_test.go` covers the override/default layering and clamping.
- Spacing follows the start that left — the pacer schedules the next call one interval after the
  attempt actually reached the provider (`started`), not after the slot it was handed, so a slow
  wake-up cannot squeeze the next call into the window.
- Pacing counts requests, so it cannot pre-empt a **token** budget. The shared free pools answer
  `429 tpm_rate_limit_exceeded` with no `X-RateLimit-*` and no `Retry-After`; nothing there names a
  cadence or a reset, so the pacer learns nothing from it and the same-provider ladder waits on the
  minute scale instead (`backoffForFailure`, 20 s then 40 s) rather than replaying into the closed
  minute at 0.5 s. A profile's `ConnectInterval`/`StreamInterval` still applies as a floor.

## 6. Providers configured from the environment

Precedence is persisted config **then** environment (`server/server.go:323`): these variables only
configure a fresh install, or a database that has no saved provider. A profile saved in the console
always wins.

| Variable | Meaning |
| --- | --- |
| `ARTEX_LLM_PROVIDER` | `anthropic` \| `openai` \| `openai-responses` \| `ollama`; inferred from the key names when empty |
| `ARTEX_LLM_MODEL` | Model id; the provider's default otherwise |
| `ARTEX_LLM_BASE_URL` | Endpoint (ollama defaults to `localhost:11434/v1`) |
| `ARTEX_LLM_PROXY` | `http`/`https`/`socks5` proxy for the model call |
| `ANTHROPIC_API_KEY` / `OPENAI_API_KEY` | Credentials; unused by ollama |
| `ARTEX_LLM_STREAM` | Streaming is the default; `false`, `0` or `off` makes env-configured calls non-streaming |

A non-streaming provider is not an unpaced one: the same pacer, refusal handling and replay ladder
apply, and `llm_usage` records every attempt the same way.
