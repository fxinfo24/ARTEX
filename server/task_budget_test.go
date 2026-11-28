package server

import (
	"testing"

	"github.com/Autumn-27/norma/llm"
)

// A task's own cap (tasks.budget_tokens / budget_turns, 0 = inherit) turns the
// ledger on without any env var, and can only tighten the instance setting: the
// effective cap per dimension is min(instance, task). The engine decides from
// that ledger, so the composition is what decides whether a run is gated.
func TestTaskBudgetCapsTightenTheInstanceCap(t *testing.T) {
	clear := func(t *testing.T) {
		for _, k := range []string{"ARTEX_TASK_BUDGET_TOKENS", "ARTEX_TASK_BUDGET_TURNS", "ARTEX_INTENT_BUDGET_TOKENS", "ARTEX_INTENT_BUDGET_TURNS"} {
			t.Setenv(k, "")
		}
	}

	// Nothing configured on either side: passthrough, exactly as before.
	clear(t)
	if e := NewEngine(nil); e.budgetFor(&Task{ID: "100"}) != nil {
		t.Fatal("no instance cap and no task cap: the ledger must stay nil")
	}

	// The task cap alone turns it on.
	clear(t)
	e := NewEngine(nil)
	onlyTask := &Task{ID: "101", BudgetTokens: 120_000, BudgetTurns: 20}
	st := e.budgetFor(onlyTask).State()
	if st.Remaining.Tokens != 120_000 || st.Remaining.Turns != 20 {
		t.Fatalf("task-only cap remaining = %d tokens / %d turns, want 120000/20", st.Remaining.Tokens, st.Remaining.Turns)
	}
	if !st.Dispatch {
		t.Fatal("a fresh 120000-token / 20-turn cap must still afford a worker")
	}

	// Instance cap lower than the task's: the operator ceiling wins.
	clear(t)
	t.Setenv("ARTEX_TASK_BUDGET_TOKENS", "10000")
	e = NewEngine(nil)
	st = e.budgetFor(&Task{ID: "102", BudgetTokens: 40_000, BudgetTurns: 3}).State()
	if st.Remaining.Tokens != 10_000 || st.Remaining.Turns != 3 {
		t.Fatalf("min(10000, 40000) remaining = %d tokens / %d turns, want 10000/3", st.Remaining.Tokens, st.Remaining.Turns)
	}

	// Instance cap higher than the task's: the task tightens.
	clear(t)
	t.Setenv("ARTEX_TASK_BUDGET_TOKENS", "100000")
	e = NewEngine(nil)
	st = e.budgetFor(&Task{ID: "103", BudgetTokens: 30_000, BudgetTurns: 4}).State()
	if st.Remaining.Tokens != 30_000 || st.Remaining.Turns != 4 {
		t.Fatalf("min(100000, 30000) remaining = %d tokens / %d turns, want 30000/4", st.Remaining.Tokens, st.Remaining.Turns)
	}

	// A task cap over the reserve blocks new workers on the same task, so the
	// cap is enforced by the existing gate and not only by the ledger numbers.
	clear(t)
	e = NewEngine(nil)
	tiny := &Task{ID: "104", BudgetTokens: 120_000}
	l := e.budgetFor(tiny)
	if e.budgetBlocksClaim(tiny) {
		t.Fatal("a 120000-token cap must still dispatch the first worker")
	}
	l.Record(llm.Usage{InputTokens: 75_000}) // remaining 45k < the default 50k worker estimate
	if !e.budgetBlocksClaim(tiny) {
		t.Fatal("a task whose remaining cap cannot pay a worker must block the claim")
	}
	if st := l.State(); st.Dispatch {
		t.Fatalf("exhausted task cap: dispatch=%v, want the gate shut", st.Dispatch)
	}
}
