package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/fxinfo24/ARTEX/db"
)

// machineToken issues a credential through the console API, the way an operator
// would, and returns its plaintext secret.
func (g *gateServer) machineToken(t *testing.T, name string, scopes ...string) string {
	t.Helper()
	if _, err := g.m.pg.Exec(`DELETE FROM api_tokens WHERE name=$1`, name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = g.m.pg.Exec(`DELETE FROM api_tokens WHERE name=$1`, name) })
	body, _ := json.Marshal(map[string]any{"name": name, "scopes": scopes})
	code, out := g.do(t, "POST", "/api/api-tokens", string(body))
	if code != http.StatusCreated {
		t.Fatalf("create credential: %d %v", code, out)
	}
	secret, _ := out["secret"].(string)
	if !strings.HasPrefix(secret, db.APITokenPrefix) {
		t.Fatalf("secret=%q, want a %s prefix", secret, db.APITokenPrefix)
	}
	return secret
}

// as calls the API with an explicit bearer token instead of the operator session.
func (g *gateServer) as(t *testing.T, token, method, path, body string) (int, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	g.s.Handler().ServeHTTP(rec, req)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

// A dispatch created by a machine credential is attributable twice: the task
// row carries the principal, and the label survives a read-back.
func TestMachineCredentialCreatesAnAttributedTask(t *testing.T) {
	g := newGateServer(t)
	secret := g.machineToken(t, "aegis-dispatcher", db.ScopeTasksCreate, db.ScopeTasksRead)

	code, body := g.as(t, secret, "POST", "/api/tasks", `{"description":"dispatch","goal":"`+gateTestGoal+`","target_gate":true}`)
	if code != http.StatusCreated {
		t.Fatalf("create task with a machine credential: %d %v", code, body)
	}
	id, _ := body["id"].(string)
	if id == "" {
		t.Fatalf("no task id in %v", body)
	}
	g.cleanupTask(t, id)
	if got := body["created_by"]; got != "machine:aegis-dispatcher" {
		t.Fatalf("created_by=%v, want machine:aegis-dispatcher", got)
	}

	// Read back through the API: the row, not just the create response, records it.
	code, body = g.as(t, secret, "GET", "/api/tasks/"+id, "")
	if code != http.StatusOK {
		t.Fatalf("read task: %d %v", code, body)
	}
	if got := body["created_by"]; got != "machine:aegis-dispatcher" {
		t.Fatalf("stored created_by=%v, want machine:aegis-dispatcher", got)
	}

	// The same route from the operator session is attributed to the human.
	code, body = g.do(t, "POST", "/api/tasks", `{"description":"operator task","goal":"`+gateTestGoal+`"}`)
	if code != http.StatusCreated {
		t.Fatalf("operator create: %d %v", code, body)
	}
	if humanID, _ := body["id"].(string); humanID != "" {
		g.cleanupTask(t, humanID)
	}
	if got := body["created_by"]; got != "ARTEX" {
		t.Fatalf("operator created_by=%v, want ARTEX", got)
	}
}

// Deny by default: a credential reaches the routes its scopes name and nothing
// else, including routes added after it was issued.
func TestMachineCredentialIsDeniedOutsideItsScopes(t *testing.T) {
	g := newGateServer(t)
	secret := g.machineToken(t, "aegis-reader", db.ScopeTasksRead)

	cases := []struct {
		name, method, path string
		want               int
	}{
		{"create a task without tasks:create", "POST", "/api/tasks", http.StatusForbidden},
		{"list every task", "GET", "/api/tasks", http.StatusForbidden},
		{"mint another credential", "POST", "/api/api-tokens", http.StatusForbidden},
		{"list credentials", "GET", "/api/api-tokens", http.StatusForbidden},
		{"change target-gate exemptions", "PUT", "/api/target-gate/exemptions", http.StatusForbidden},
		{"approve an intercepted call", "POST", "/api/intercept/pending/1/decide", http.StatusForbidden},
		{"control a task without tasks:control", "POST", "/api/tasks/1/control", http.StatusForbidden},
		{"declare scope without tasks:scope", "POST", "/api/tasks/1/scope", http.StatusForbidden},
		{"read the console file manager", "GET", "/api/workspace/list", http.StatusForbidden},
	}
	for _, c := range cases {
		code, body := g.as(t, secret, c.method, c.path, "{}")
		if code != c.want {
			t.Errorf("%s: %d %v, want %d", c.name, code, body, c.want)
		}
	}

	// The denial names the missing scope rather than pretending the route is absent.
	_, body := g.as(t, secret, "POST", "/api/tasks", `{}`)
	if msg, _ := body["error"].(string); !strings.Contains(msg, db.ScopeTasksCreate) {
		t.Fatalf("error=%q, want it to name %s", msg, db.ScopeTasksCreate)
	}
}

// Evidence reads are their own scope: a verifier needs the recorded bytes, and a
// token without the scope must not see them (nor any other traffic route).
func TestMachineCredentialReadsTrafficOnlyWithItsScope(t *testing.T) {
	g := newGateServer(t)
	reader := g.machineToken(t, "aegis-traffic-reader", db.ScopeTrafficRead)
	taskOnly := g.machineToken(t, "aegis-task-only", db.ScopeTasksRead)

	for _, path := range []string{"/api/traffic", "/api/traffic/exchange?id=not-a-capture"} {
		code, body := g.as(t, reader, "GET", path, "")
		// 200 with an empty list, or 404 for an unknown exchange: both mean the
		// request reached the handler instead of being refused by routing.
		if code != http.StatusOK && code != http.StatusNotFound {
			t.Fatalf("GET %s with traffic:read: %d %v, want the handler to run", path, code, body)
		}
		if code, body := g.as(t, taskOnly, "GET", path, ""); code != http.StatusForbidden {
			t.Fatalf("GET %s without traffic:read: %d %v, want 403", path, code, body)
		}
	}

	// Holding traffic:read grants nothing else: deleting captures stays closed.
	if code, body := g.as(t, reader, "DELETE", "/api/traffic?host=example.test", ""); code != http.StatusForbidden {
		t.Fatalf("DELETE /api/traffic with traffic:read: %d %v, want 403", code, body)
	}
}

// A machine credential is not a session: it cannot satisfy a human approval.
func TestMachineCredentialCannotApprove(t *testing.T) {
	g := newGateServer(t)
	secret := g.machineToken(t, "aegis-approver", db.ScopeTasksRead, db.ScopeTasksControl)

	for _, path := range []string{"/api/target-gate/exemptions", "/api/intercept/pending/1/always-allow"} {
		if code, body := g.as(t, secret, "POST", path, `{"exemptions":[]}`); code != http.StatusForbidden {
			t.Fatalf("POST %s with a machine credential: %d %v, want 403", path, code, body)
		}
	}
}

func TestRevokedMachineCredentialIsRejected(t *testing.T) {
	g := newGateServer(t)
	secret := g.machineToken(t, "aegis-revoked", db.ScopeTasksRead)

	tokens, err := g.m.pg.ListAPITokens()
	if err != nil {
		t.Fatal(err)
	}
	var id int64
	for _, tok := range tokens {
		if tok.Name == "aegis-revoked" {
			id = tok.ID
		}
	}
	if id == 0 {
		t.Fatal("issued credential not found in the list")
	}
	if code, body := g.do(t, "DELETE", "/api/api-tokens/"+strconv.FormatInt(id, 10), ""); code != http.StatusOK {
		t.Fatalf("revoke: %d %v", code, body)
	}
	if code, body := g.as(t, secret, "GET", "/api/tasks/1", ""); code != http.StatusUnauthorized {
		t.Fatalf("revoked credential: %d %v, want 401", code, body)
	}
	if code, body := g.as(t, secret, "GET", "/api/tasks", ""); code != http.StatusUnauthorized {
		t.Fatalf("revoked credential on an unlisted route: %d %v, want 401", code, body)
	}
}

// The reason the credential exists: rotating the operator password drops every
// console session but leaves the machine working.
func TestMachineCredentialSurvivesAPasswordRotation(t *testing.T) {
	g := newGateServer(t)
	secret := g.machineToken(t, "aegis-rotation", db.ScopeTasksRead)

	g.s.applyPasswordVersion(g.s.pwdVersion.Load() + 1)
	t.Cleanup(func() { g.s.applyPasswordVersion(0) })

	if code, body := g.do(t, "GET", "/api/tasks", ""); code != http.StatusUnauthorized {
		t.Fatalf("operator session after a password change: %d %v, want 401", code, body)
	}
	if code, body := g.as(t, secret, "GET", "/api/tasks/1", ""); code == http.StatusUnauthorized {
		t.Fatalf("machine credential was dropped by a password change: %d %v", code, body)
	}
}

// The plaintext secret exists only in the create response; the list never
// carries it, and a credential cannot read the list at all.
func TestAPITokenSecretIsReturnedOnce(t *testing.T) {
	g := newGateServer(t)
	secret := g.machineToken(t, "aegis-once", db.ScopeTasksRead)

	code, body := g.do(t, "GET", "/api/api-tokens", "")
	if code != http.StatusOK {
		t.Fatalf("list: %d %v", code, body)
	}
	raw, _ := json.Marshal(body)
	if strings.Contains(string(raw), strings.TrimPrefix(secret, db.APITokenPrefix)) {
		t.Fatal("the list response contains the plaintext secret")
	}
	scopes, _ := body["scopes"].([]any)
	if len(scopes) == 0 {
		t.Fatalf("list response does not advertise the grantable scopes: %v", body)
	}
}

// A dispatcher cannot approve a target, so the task read has to say what is
// waiting instead of leaving it to guess from a bound that later expires: the
// field names the target while the decision is open and is absent after it.
func TestTaskReadNamesAPendingTargetApproval(t *testing.T) {
	g := newGateServer(t)
	secret := g.machineToken(t, "aegis-approval", db.ScopeTasksCreate, db.ScopeTasksRead)

	code, body := g.as(t, secret, "POST", "/api/tasks", `{"description":"dispatch","goal":"`+gateTestGoal+`","target_gate":true}`)
	if code != http.StatusCreated {
		t.Fatalf("create task: %d %v", code, body)
	}
	id, _ := body["id"].(string)
	if id == "" {
		t.Fatalf("no task id in %v", body)
	}
	g.cleanupTask(t, id)
	taskID, err := strconv.ParseInt(id, 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = g.m.pg.Exec(`DELETE FROM intercept_pending WHERE task_id=$1`, id)
		_, _ = g.m.pg.Exec(`DELETE FROM target_pins WHERE task_id=$1`, taskID)
	})

	if code, body := g.as(t, secret, "GET", "/api/tasks/"+id, ""); code != http.StatusOK || body["pending_target_approval"] != nil {
		t.Fatalf("before any request: %d %v", code, body)
	}

	requestID, _, err := g.m.pg.FindOrCreateTargetRequest(db.TargetRequest{
		Scope: db.TargetScopeRef{TaskID: taskID}, Host: "pending.example.com", Port: 443,
		AgentName: "worker", ToolName: "WebFetch", Reason: "target is not approved",
		Audit: &db.InterceptAudit{
			Correlation: "unavailable", InitialAction: "ask", ExecutionStatus: "not_started",
			Targets: []db.InterceptTarget{{Host: "pending.example.com", Port: 443, Kind: "domain",
				ResolvedIPs: []string{"203.0.113.9"}, Resolver: "system", ResolvedAt: time.Now().UTC(),
				Reason: "no_pin", Outcome: "requested"}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	code, body = g.as(t, secret, "GET", "/api/tasks/"+id, "")
	if code != http.StatusOK {
		t.Fatalf("read task while a decision is open: %d %v", code, body)
	}
	if got := body["pending_target_approval"]; got != "pending.example.com:443" {
		t.Fatalf("pending_target_approval=%v, want pending.example.com:443", got)
	}

	if _, ok, err := g.m.pg.ResolveTargetRequest(requestID, false, "ARTEX", "127.0.0.1"); err != nil || !ok {
		t.Fatalf("deny the request: ok=%v err=%v", ok, err)
	}
	code, body = g.as(t, secret, "GET", "/api/tasks/"+id, "")
	if code != http.StatusOK || body["pending_target_approval"] != nil {
		t.Fatalf("after the decision: %d %v", code, body)
	}
}
