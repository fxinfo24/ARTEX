# Scoped API tokens

ARTEX has one operator account: the console session is an HS256 JWT for the
subject `ARTEX`, tied to the password version. That is the right model for a
human at the console and the wrong one for a program: every request a machine
makes would be recorded as the operator, and a password change would revoke
every machine token at once, mid-run.

An **API token** is a named, scope-limited credential for a program. It is a
separate principal, it has its own lifetime, and it appears as itself in the
audit trail.

## Issue, list, revoke

In the console, **Settings → API tokens** lists every credential, issues one
(name + scopes) and revokes one. The secret is shown once, in that card, right
after creation; the list never carries it again.

The three endpoints are also available to the operator session only. A token
cannot mint or revoke another token.

```bash
TOKEN=$(curl -s -X POST http://127.0.0.1:8787/api/auth/login \
  -d '{"username":"ARTEX","password":"…"}' | jq -r .token)

# Issue: the secret is in this response and nowhere else.
curl -s -X POST http://127.0.0.1:8787/api/api-tokens \
  -H "Authorization: Bearer $TOKEN" \
  -d '{"name":"aegis-dispatcher","scopes":["tasks:create","tasks:read","tasks:scope","tasks:control","traffic:read"]}'
# → {"token":{"id":1,"name":"aegis-dispatcher","scopes":[…],…},"secret":"artex_1_…"}

# List: active first, then revoked history. Never contains a secret.
curl -s http://127.0.0.1:8787/api/api-tokens -H "Authorization: Bearer $TOKEN"

# Revoke: immediate, and independent of the operator password.
curl -s -X DELETE http://127.0.0.1:8787/api/api-tokens/1 -H "Authorization: Bearer $TOKEN"
```

Then call the API with the secret as a bearer token:

```bash
curl -s http://127.0.0.1:8787/api/tasks/12 \
  -H "Authorization: Bearer artex_1_…"
```

## Scopes

A scope names an API family. Every route a token may reach is listed
explicitly in `machineMux` (`server/apitokens.go`); anything not listed is
refused, so a route added later is not reachable by existing tokens.

| Scope | Reaches |
|---|---|
| `tasks:create` | `POST /api/tasks` |
| `tasks:read` | `GET /api/tasks/{id}`, `GET /api/tasks/{id}/goals`, `GET /api/tasks/{id}/outcome` |
| `tasks:scope` | `POST /api/tasks/{id}/scope` |
| `tasks:control` | `POST /api/tasks/{id}/control` |
| `traffic:read` | `GET /api/traffic`, `GET /api/traffic/exchange` |

Everything else answers `403`, including `GET /api/tasks` (list), the console
file manager, the intercept and approval routes, the token endpoints
themselves, and everything in the traffic store that is not a read — delete,
replay, stream and the rewrite/hook editors. Grant the shortest list the program
actually calls.

## What a token cannot do

- **Approve.** Target-gate decisions and intercept approvals read the operator
  session (`approver`), which a token is not. A program told to respect the
  gate cannot satisfy it.
- **Act as a session cookie.** A token is accepted from
  `Authorization: Bearer` only. The cookie and `?token=` forms exist for the
  browser; a long-lived machine secret does not ride along on requests a page
  attaches by itself.
- **Survive revocation or rotation of the row.** Revoking sets `revoked_at` and
  the credential stops working on the next request. Rotating the operator
  password does *not* touch tokens — that is the point — so revoke the old token
  when you replace it.

## Storage and audit

- Only `sha256(secret)` is stored (`api_tokens.secret_hash`). The plaintext
  token is returned once, at creation, and cannot be read back.
- `name` is unique only among active rows, so a rotation can reuse the label
  while the revoked row stays as history.
- `last_used_at` is updated at most once a minute, so a polling client does not
  write on every request.
- `tasks.created_by` records the creator of every task: `ARTEX` for the console,
  `machine:<name>` for a token, `''` when unknown (rows created before
  attribution, and agent-spawned tasks). `GET /api/tasks/{id}` returns it as
  `created_by`, and the creation log line names the creator too.
- A token cannot decide the target gate, so the task read also says what is
  waiting for one: `pending_target_approval` (`"host:port"`, absent when nothing
  waits) names the target the task is blocked on until an operator approves it.
  It is read from that task's open `intercept_pending` row, so this added no route
  and no approval scope — reading it cannot let a credential approve anything.