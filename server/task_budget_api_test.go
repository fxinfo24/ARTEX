package server

import (
	"net/http"
	"testing"

	"github.com/Autumn-27/artex/db"
)

// A caller that opens a bounded run can cap this task's budget over the API: the
// values land on the row, come back in the create response and on a later read,
// and a nonsensical value is refused instead of silently stored.
func TestTaskBudgetOverTheAPI(t *testing.T) {
	g := newGateServer(t)
	secret := g.machineToken(t, "aegis-budget", db.ScopeTasksCreate, db.ScopeTasksRead)

	code, body := g.as(t, secret, "POST", "/api/tasks",
		`{"description":"bounded dispatch","goal":"`+gateTestGoal+`","budget_tokens":60000,"budget_turns":5}`)
	if code != http.StatusCreated {
		t.Fatalf("create task with a budget: %d %v", code, body)
	}
	id, _ := body["id"].(string)
	g.cleanupTask(t, id)
	if got := num(body["budget_tokens"]); got != 60000 {
		t.Fatalf("create response budget_tokens = %v, want 60000", body["budget_tokens"])
	}
	if got := num(body["budget_turns"]); got != 5 {
		t.Fatalf("create response budget_turns = %v, want 5", body["budget_turns"])
	}

	code, body = g.as(t, secret, "GET", "/api/tasks/"+id, "")
	if code != http.StatusOK {
		t.Fatalf("read task: %d %v", code, body)
	}
	if got := num(body["budget_tokens"]); got != 60000 {
		t.Fatalf("read-back budget_tokens = %v, want 60000", body["budget_tokens"])
	}
	if got := num(body["budget_turns"]); got != 5 {
		t.Fatalf("read-back budget_turns = %v, want 5", body["budget_turns"])
	}

	// Omitted means 0 = inherit the instance setting.
	code, body = g.as(t, secret, "POST", "/api/tasks", `{"description":"unbounded","goal":"`+gateTestGoal+`"}`)
	if code != http.StatusCreated {
		t.Fatalf("create task without a budget: %d %v", code, body)
	}
	if id, _ := body["id"].(string); id != "" {
		g.cleanupTask(t, id)
	}
	if got := num(body["budget_tokens"]); got != 0 {
		t.Fatalf("omitted budget_tokens = %v, want 0", body["budget_tokens"])
	}

	// A negative cap is a caller bug, not "inherit": refuse it.
	code, body = g.as(t, secret, "POST", "/api/tasks",
		`{"description":"negative budget","goal":"`+gateTestGoal+`","budget_tokens":-1}`)
	if code != http.StatusBadRequest {
		t.Fatalf("negative budget: code %d, want 400 (%v)", code, body)
	}
	if id, _ := body["id"].(string); id != "" {
		g.cleanupTask(t, id)
	}
}

// num reads a JSON number out of an untyped API response.
func num(v any) float64 {
	f, _ := v.(float64)
	return f
}
