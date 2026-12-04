package server

import (
	"net/http"
	"testing"

	"github.com/fxinfo24/ARTEX/db"
)

// rowStatus is the persisted lifecycle status of a task, the value a restart
// reads back when it decides what to resume.
func (g *gateServer) rowStatus(t *testing.T, taskID string) string {
	t.Helper()
	var status string
	if err := g.m.pg.QueryRow(`SELECT status FROM tasks WHERE id=$1`, taskID).Scan(&status); err != nil {
		t.Fatalf("read task status: %v", err)
	}
	return status
}

// An admitted run is recorded as running on the row, so a task that was executing
// when ARTEX stopped is distinguishable from one that only ever existed.
func TestAdmissionPersistsRunningStatus(t *testing.T) {
	g := newGateServer(t)
	secret := g.machineToken(t, "aegis-runner", db.ScopeTasksCreate, db.ScopeTasksRead)

	code, body := g.as(t, secret, "POST", "/api/tasks", `{"description":"persisted run","goal":"`+gateTestGoal+`"}`)
	if code != http.StatusCreated {
		t.Fatalf("create task: %d %v", code, body)
	}
	id, _ := body["id"].(string)
	g.cleanupTask(t, id)
	if got := g.rowStatus(t, id); got != "running" {
		t.Fatalf("persisted status = %q, want running", got)
	}
}

// Recovery starts the engine of an admitted task, so it also has to record the run:
// otherwise a task that survived a restart keeps saying "created" while it works,
// which is the state that made a resumed task look frozen.
func TestRecoveryRecordsResumedRuns(t *testing.T) {
	g := newGateServer(t)
	task := g.newTask(t, db.TaskCreateOptions{})
	if err := g.m.SetTaskRunning(task.ID); err != nil {
		t.Fatal(err)
	}
	g.s.restoreTaskRuntimes()
	if got := g.rowStatus(t, task.ID); got != "running" {
		t.Fatalf("persisted status after recovery = %q, want running", got)
	}
}

// The other half of that rule: a task nobody admitted was never started, so a
// restart must leave it alone instead of spending a run the operator never asked for.
func TestRecoveryLeavesUnadmittedTasksAlone(t *testing.T) {
	g := newGateServer(t)
	task := g.newTask(t, db.TaskCreateOptions{})
	g.s.restoreTaskRuntimes()
	if got := g.rowStatus(t, task.ID); got != "created" {
		t.Fatalf("persisted status after recovery = %q, want created (never admitted)", got)
	}
}

// Opening a task starts its planner without an admission, so the row has to record
// that run too; a finished run is left alone, because viewing it must not reopen it.
func TestOpeningATaskPersistsRunningStatus(t *testing.T) {
	g := newGateServer(t)
	task := g.newTask(t, db.TaskCreateOptions{})
	if got := g.rowStatus(t, task.ID); got != "created" {
		t.Fatalf("new task persisted status = %q, want created", got)
	}

	code, body := g.do(t, "POST", "/api/active", `{"id":"`+task.ID+`"}`)
	if code != http.StatusOK {
		t.Fatalf("set active: %d %v", code, body)
	}
	if got := g.rowStatus(t, task.ID); got != "running" {
		t.Fatalf("persisted status after opening = %q, want running", got)
	}

	// A terminal run stays terminal: opening it is a view, not a revive.
	if won, err := g.m.SetTaskStatusGuarded(task.ID, "done", ""); err != nil || !won {
		t.Fatalf("settle task done: won=%v err=%v", won, err)
	}
	if code, body := g.do(t, "POST", "/api/active", `{"id":"`+task.ID+`"}`); code != http.StatusOK {
		t.Fatalf("set active on a finished task: %d %v", code, body)
	}
	if got := g.rowStatus(t, task.ID); got != "done" {
		t.Fatalf("persisted status after opening a finished task = %q, want done", got)
	}
}
