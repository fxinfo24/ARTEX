package server

import (
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/fxinfo24/ARTEX/db"
)

// A report is a client-facing claim. If a lookup fails, the request must fail —
// rendering "0 findings" because a query errored tells the client their site is clean.
func TestReportFailsWhenALookupFails(t *testing.T) {
	skipWithoutDSN(t)
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	created, err := m.CreateTaskWithOptions("report error handling", "prove the report fails loudly", db.TaskCreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	// The manager's pool is closed mid-test, so clean up through a fresh connection.
	t.Cleanup(func() {
		dsn, _, err := db.DSN()
		if err != nil {
			return
		}
		d, err := db.Open(dsn)
		if err != nil {
			return
		}
		defer d.Close()
		if id, perr := strconv.ParseInt(created.ID, 10, 64); perr == nil {
			_ = d.DeleteTask(id)
		}
	})

	s := &Server{m: m}
	task, ok := m.Task(created.ID)
	if !ok {
		t.Fatal("task not registered with the manager")
	}

	// Healthy database: the report renders.
	w := httptest.NewRecorder()
	s.getReport(w, httptest.NewRequest("GET", "/api/report?task="+task.ID, nil))
	if w.Code != 200 {
		t.Fatalf("healthy report status=%d body=%.300s", w.Code, w.Body.String())
	}

	// Database fault: the report must refuse rather than claim an empty result.
	if err := m.pg.Close(); err != nil {
		t.Fatalf("close pool: %v", err)
	}
	w = httptest.NewRecorder()
	s.getReport(w, httptest.NewRequest("GET", "/api/report?task="+task.ID, nil))
	if w.Code != 500 {
		t.Fatalf("faulted report status=%d, want 500 (body=%.300s)", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "report unavailable") {
		t.Fatalf("unhelpful failure body: %.300s", w.Body.String())
	}
}
