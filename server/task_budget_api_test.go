package server

import (
	"net/http"
	"strconv"
	"testing"

	"github.com/fxinfo24/ARTEX/db"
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

// A run that settled on its budget is not a dead task: the cap can be raised
// after creation, and the same request can start a fresh run so the task keeps
// working. The live task carries the new caps too, because the ledger is built
// from the task, not from the row.
func TestRaiseTaskBudgetAfterCreation(t *testing.T) {
	g := newGateServer(t)
	task := g.newTask(t, db.TaskCreateOptions{BudgetTokens: 60000, BudgetTurns: 5})
	path := "/api/tasks/" + task.ID + "/budget"

	code, body := g.do(t, "POST", path, `{"budget_tokens":250000,"budget_turns":9}`)
	if code != http.StatusOK {
		t.Fatalf("raise budget: %d %v", code, body)
	}
	if got := num(body["budget_tokens"]); got != 250000 {
		t.Fatalf("response budget_tokens = %v, want 250000", body["budget_tokens"])
	}
	if got := num(body["budget_turns"]); got != 9 {
		t.Fatalf("response budget_turns = %v, want 9", body["budget_turns"])
	}
	if body["resumed"] != false {
		t.Fatalf("a live task must not be revived by a budget raise: %v", body)
	}
	if task.BudgetTokens != 250000 || task.BudgetTurns != 9 {
		t.Fatalf("live task budget = %d/%d, want 250000/9", task.BudgetTokens, task.BudgetTurns)
	}
	id, err := strconv.ParseInt(task.ID, 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	row, err := g.m.pg.GetTask(id)
	if err != nil || row == nil {
		t.Fatalf("read task row: %v", err)
	}
	if row.BudgetTokens != 250000 || row.BudgetTurns != 9 {
		t.Fatalf("persisted budget = %d/%d, want 250000/9", row.BudgetTokens, row.BudgetTurns)
	}

	// A settled task continues from the same request instead of staying dead.
	if won, err := g.m.SetTaskStatusGuarded(task.ID, "timeout", db.EndReasonBudget); err != nil || !won {
		t.Fatalf("settle task on budget: won=%v err=%v", won, err)
	}
	code, body = g.do(t, "POST", path, `{"budget_tokens":500000,"budget_turns":12,"continue":true}`)
	if code != http.StatusOK {
		t.Fatalf("raise and continue: %d %v", code, body)
	}
	if body["resumed"] != true {
		t.Fatalf("a terminal task must be revived by continue: %v", body)
	}
	if status, _ := body["status"].(string); status == "" || status == "timeout" {
		t.Fatalf("status after continue = %v, want a live status", body["status"])
	}

	// A negative cap is a caller bug, not "unlimited": refuse it, and refuse a
	// body that changes nothing at all.
	if code, _ := g.do(t, "POST", path, `{"budget_tokens":-1}`); code != http.StatusBadRequest {
		t.Fatalf("negative budget: code %d, want 400", code)
	}
	if code, _ := g.do(t, "POST", path, `{}`); code != http.StatusBadRequest {
		t.Fatalf("empty budget patch: code %d, want 400", code)
	}
}

// num reads a JSON number out of an untyped API response.
func num(v any) float64 {
	f, _ := v.(float64)
	return f
}
