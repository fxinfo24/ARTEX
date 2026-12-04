package server

import (
	"net/http"
	"strings"
	"testing"

	"github.com/fxinfo24/ARTEX/db"
)

// Pausing and resuming name the caller: the reply and the activity feed agree on
// whether the operator session, a machine credential or a chat user asked, so a
// run that stopped under a token is not mistaken for someone clicking Pause in
// the console.
func TestTaskControlNamesTheActor(t *testing.T) {
	g := newGateServer(t)
	task := g.newTask(t, db.TaskCreateOptions{})
	secret := g.machineToken(t, "aegis-pauser", db.ScopeTasksControl, db.ScopeTasksRead)

	code, body := g.as(t, secret, "POST", "/api/tasks/"+task.ID+"/control", `{"action":"pause"}`)
	if code != http.StatusOK {
		t.Fatalf("pause via machine credential: %d %v", code, body)
	}
	if got := body["actor"]; got != "machine:aegis-pauser" {
		t.Fatalf("reply actor = %v, want machine:aegis-pauser", got)
	}
	if summary := g.lastActivitySummary(t, task.ExpID); !strings.Contains(summary, "paused by machine:aegis-pauser") {
		t.Fatalf("activity = %q, want the pause and the credential that asked", summary)
	}

	// The console session is recorded as its JWT subject, not as anonymous.
	code, body = g.do(t, "POST", "/api/tasks/"+task.ID+"/control", `{"action":"resume"}`)
	if code != http.StatusOK {
		t.Fatalf("resume via operator session: %d %v", code, body)
	}
	if got := body["actor"]; got != "ARTEX" {
		t.Fatalf("reply actor = %v, want ARTEX", got)
	}
	if summary := g.lastActivitySummary(t, task.ExpID); !strings.Contains(summary, "resumed by ARTEX") {
		t.Fatalf("activity = %q, want the resume and the operator", summary)
	}
}

// A pause records when it began, so a reader can show how long it has lasted and
// a restart can tell a paused run from a stalled one; resuming clears the stamp.
func TestPauseStampsPausedAt(t *testing.T) {
	g := newGateServer(t)
	task := g.newTask(t, db.TaskCreateOptions{})
	path := "/api/tasks/" + task.ID

	code, body := g.do(t, "POST", path+"/control", `{"action":"pause"}`)
	if code != http.StatusOK {
		t.Fatalf("pause: %d %v", code, body)
	}
	if got := num(body["paused_at"]); got <= 0 {
		t.Fatalf("pause reply paused_at = %v, want the pause start", body["paused_at"])
	}
	code, body = g.do(t, "GET", path, "")
	if code != http.StatusOK {
		t.Fatalf("read paused task: %d %v", code, body)
	}
	if got := num(body["paused_at"]); got <= 0 {
		t.Fatalf("read-back paused_at = %v, want the persisted pause start", body["paused_at"])
	}

	code, body = g.do(t, "POST", path+"/control", `{"action":"resume"}`)
	if code != http.StatusOK {
		t.Fatalf("resume: %d %v", code, body)
	}
	if _, present := body["paused_at"]; present {
		t.Fatalf("resume kept paused_at=%v", body["paused_at"])
	}
	code, body = g.do(t, "GET", path, "")
	if code != http.StatusOK {
		t.Fatalf("read resumed task: %d %v", code, body)
	}
	if num(body["paused_at"]) != 0 {
		t.Fatalf("read-back paused_at = %v after resume, want none", body["paused_at"])
	}
}

// lastActivitySummary is the newest activity line recorded for an exploration.
func (g *gateServer) lastActivitySummary(t *testing.T, expID int64) string {
	t.Helper()
	var summary string
	if err := g.m.pg.QueryRow(`SELECT summary FROM activity WHERE exploration_id=$1 ORDER BY id DESC LIMIT 1`, expID).Scan(&summary); err != nil {
		t.Fatalf("read activity: %v", err)
	}
	return summary
}
