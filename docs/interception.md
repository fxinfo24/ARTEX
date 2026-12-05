# Interception and approval

Every tool call an agent wants to make passes a gate that can **allow** it, **deny** it, or hold
it for a **human decision**. The gate is what stops a prompt-injected instruction inside a fetched
page from becoming a shell command, and it is the reason an autonomous task can be left running at
all. This page is the decision model: who decides, in what order, and what happens when nobody
answers.

## 1. Order of decisions

`Guard.applyIntercept` (`guard/guard.go:151`) is the only entry. The order is fixed, and each step
can end the call:

```
tool call
  │
  ├─ target-only guard (planner / main agent)?  ── built-in deny rules only ──► deny
  │
  ├─ persistence tool (custom tool / MCP / skill)? ── built-in ask rule ──► ask
  │
  ├─ user rules, highest priority first ──► allow │ deny │ ask  (first match wins)
  │
  ├─ no rule matched ──► LLM fallback judge ──► allow │ ask │ deny
  │
  ├─ target gate (asset allowlist / pins) ──► block, or one merged approval request
  │
  ├─ ask ──► pending row + block until decided or timed out
  │
  └─ stateful guard (per task+host mutation lease) ──► block while another call holds it
```

Notes that are easy to get wrong:

- **A rule that matches stops the search.** Rules are evaluated `priority DESC, id` and the first
  match wins (`db/intercept.go:59`, `intercept/intercept.go:714`). Priority is the whole ordering
  mechanism — there is no per-tool specificity tie-break.
- **allow rules never short-circuit the target gate.** A rule (or the judge) saying "allow" is about
  the tool, not about the addresses; the gate still runs and can still block.
- **The judge runs only when no rule matched**, never to override a rule.
- **A deny is immediate.** It does not create a pending row — it logs a `denied` history entry and
  returns a block to the model.
- **Fail closed.** If the rule set cannot be read, `Match` denies (`storeUnreadableDecision`). If the
  enabled-tools setting cannot be read, every tool is treated as enabled so it reaches the rule path,
  where `Match` denies.

## 2. Rules

`intercept_rules`, one row per rule (`db/intercept.go:12`):

| Field | Values | Meaning |
| --- | --- | --- |
| `enabled` | bool | A disabled rule is skipped entirely |
| `priority` | int | Higher wins; ties broken by id |
| `match_type` | `substring` \| `regex` \| `argv` | How the pattern is compared |
| `match_target` | `tool_name` \| `tool_input` | What is compared. `argv` forces `tool_input` (Bash only) |
| `pattern` | text | Substring, regular expression, or derived argv prefix — depends on `match_type` |
| `action` | `allow` \| `deny` \| `ask` | The verdict |
| `message` | text | Shown to the model (and in the approval card); a default is used when empty |
| `timeout_enabled`, `timeout_seconds`, `timeout_action` | bool, int, `allow`\|`deny` | Per-rule timeout for `ask` (§5) |

`argv` is deliberately asymmetric between actions (`ruleMatches`, `intercept/intercept.go:808`):

- **allow** applies only to a single simple command, matching the **exact derived prefix**, and is
  rejected by the argv denylist when the command could escape it — a pipeline, redirection, wrapper
  (`env`, `sudo`, `xargs`, `find -exec`, a shell `-c`), substitution or expansion does not inherit an
  allow.
- **deny** and **ask** walk **every** simple command in a compound Bash line, strip known wrappers,
  and recurse into `eval` / `shell -c` payloads.

That asymmetry is intentional: a miss on an allow would permit more than the operator intended,
while a miss on a deny would fail to block what they forbade.

Built-in rules are seed data whose names start with `[built-in]`: deny rules for the dangerous
shapes, and ask rules for **persistence tools** — `create_custom_tool`, `update_custom_tool`,
`create_mcp`, `update_mcp`, `create_skill`, `update_skill_file` (`intercept/persistence.go:9`).
Those six always meet their approval, in every guard mode, because what they write runs on the host
or becomes agent instructions later. No agent-callable tool can edit the rules; only the console can.

## 3. Which tools enter the gate

Only tools in the intercept-enabled set go through rules and judge; everything else is allowed
unless the target gate or the stateful guard blocks it. The default set (`intercept/intercept.go:272`)
is `Bash`, `WebFetch`, `web_search`, `shell_open`, `shell_send`, `Write`, `Edit`, `MultiEdit`,
`ExecuteExtraTool`, `Monitor` — the tools that execute something, reach the network, write files, or
dispatch third-party/MCP code. It is editable through `GET/PUT /api/intercept/tool-config`.

The planner and main agent run a **target-only** guard: for them only the built-in deny rules and the
persistence approvals apply, not user rules or the judge (`guard/guard.go:156`).

## 4. The LLM fallback judge

For a tool call that matches no rule, an optional judge can classify it. It never runs for the
target-only guard.

| Setting | Default | Effect |
| --- | --- | --- |
| `llm_judge_enabled` | `false` | Judge off means an unmatched call is allowed, as before |
| `llm_judge_mode` | `closed` | `closed`: the code owns the questions and decides in code. `freeform`: the model answers allow/ask/deny |
| `llm_judge_profile_id` | `0` | Judge model profile; `0` follows the active/default profile |
| `llm_judge_prompt` | built-in | In closed mode this is treated as **operator policy data**, not instructions |
| `llm_judge_timeout_seconds` | `15` | One judgement |
| `llm_judge_fail_action` | `ask` | Freeform only: verdict when the call fails or the reply is unparseable |
| `llm_judge_ask_timeout_seconds` | `300` | Human approval window for a judge `ask` |
| `llm_judge_ask_timeout_action` | `deny` | Verdict if that window elapses |

The fail-safe rule: **a judge never allows by accident.** In closed mode every failure — no
completer, unreadable arguments, unexpected reply — becomes `ask`. In freeform mode a failure becomes
`llm_judge_fail_action`, which defaults to `ask`. A verdict from the judge carries no rule id (the
history shows `decided_by = model`), and its reasoning is prefixed so it is distinguishable from a
rule's message.

Endpoints: `GET/PUT /api/intercept/judge`.

## 5. `ask`: the pending approval flow

1. `HandleAsk` (`intercept/intercept.go:881`) inserts an `intercept_pending` row carrying the tool
   name, the full input, the rule (or model) that asked, and the audit trail (run id, tool-use id).
2. It registers a channel for the decision **and then re-reads the row**, so a decision made by a
   polling client between the INSERT and the registration is not lost.
3. It emits an activity card — into the conversation stream for chat, into the task's activity
   stream for a background task (`convID == 0`). The approvals page and sidebar badge see the row.
4. The calling goroutine **blocks**. There is no polling: the decision is delivered on the channel.
5. The decision arrives through `POST /api/intercept/pending/{id}/decide`, which resolves the row and
   records the approver's token subject and remote address (`Decide`, `intercept/intercept.go:972`).
   A second decision on the same row fails with `ErrAlreadyDecided` rather than overwriting.

Timeouts, in the order they apply:

| Situation | Result |
| --- | --- |
| Rule has `timeout_enabled = false` | Waits indefinitely; only a decision or the work being cancelled ends it |
| Rule has `timeout_enabled = true` | After `timeout_seconds` (60 if unset), the rule's `timeout_action` is applied and the row is resolved as `timeout` by `system` |
| Work cancelled / task killed while waiting | Resolved `denied` with "work cancelled", marked `not_executed`, call blocked |
| Judge `ask` | Carries `llm_judge_ask_timeout_*` on the decision, so the same mechanism handles it |

If a worker context is already cancelled when the `ask` is reached, no pending row is created at all —
the call is blocked immediately, which keeps an aborted task from leaving orphaned approvals.

Related endpoints: `GET /api/intercept/pending`, `GET /api/intercept/pending/{id}`,
`POST /api/intercept/pending/batch-decide`, and `POST /api/intercept/pending/{id}/always-allow`, which
creates an argv allow rule from the request **and leaves the request pending** — the rule applies to
the next call, this one still needs a decision.

## 6. Audit and history

Every decision — rule, model, human, timeout, cancellation — lands in `intercept_pending` as a row
with a status (`pending`, `allowed`, `denied`, `timeout`) and `decided_by` (`human`, `rule`, `model`,
`system`), plus the full input, message and audit record. Allow and deny are logged without blocking
(`Log`, `intercept/intercept.go:861`); only `ask` blocks.

Read it back with `GET /api/intercept/history`, `GET /api/intercept/history/{id}` and
`GET /api/intercept/history/{id}/execution` (what actually ran), or per task with
`GET /api/intercept/task/{taskID}`. Rule management is `GET/POST /api/intercept/rules`,
`PUT/DELETE /api/intercept/rules/{id}`, `POST /api/intercept/rules/{id}/toggle`.

Pending rows also carry a **risk report** (`intercept/risk.go:10`): a deterministic 0–100 score with
reasons, `low` < 30, `medium` 30–69, `high` ≥ 70. It is computed when the row is read and never
stored, so editing the signals re-scores every open request instead of freezing a stale judgement.

## 7. Related gates

- **Target gate and pins** decide by *address*, not by tool: which hosts/assets a call may reach,
  with a human approval creating the pin. See `docs/vulnerability-traffic-evidence.md`,
  `docs/traffic-socks5.md` and `docs/traffic-transparent.md` for the dial-time enforcement, and
  `docs/scoped-api-tokens.md` for how the pending target request is surfaced to an API client.
- **Stateful guard** holds a per-(task, host) lease so two calls cannot mutate the same target at
  once (`ARTEX_STATEFUL_GUARD`, TTL `ARTEX_STATEFUL_LEASE_TTL_S`, default 900 s).

## 8. Where the code is

| Concern | File |
| --- | --- |
| Rule evaluation, judge, `ask`, decide | `intercept/intercept.go` |
| argv grammar (allow prefix vs deny walk) | `intercept/argv.go`, `intercept/argv_compound.go` |
| Persistence-tool approvals | `intercept/persistence.go` |
| Closed-mode judge questions (code-owned) | `intercept/closed_judge.go` |
| Deterministic risk report | `intercept/risk.go` |
| Pipeline order, blocking | `guard/guard.go` |
| Target gate and pins | `intercept/target*.go` |
| Rule/row persistence | `db/intercept.go` |

Tests: `intercept/argv_test.go`, `intercept/closed_judge_test.go`, `intercept/risk_test.go`,
`intercept/persistence_test.go`, `guard/guard_test.go`, `guard/judge_precedence_test.go`.
