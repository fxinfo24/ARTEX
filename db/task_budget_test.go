package db

import "testing"

// A task's run-budget caps round-trip through the row (INSERT and the shared
// scanTask column list) and survive a fresh read, so the engine sees them after
// a restart rather than only in the creating process.
func TestTaskBudgetCapsPersist(t *testing.T) {
	d, err := Open(testDSN(t))
	if err != nil {
		SkipPGUnavailable(t, err)
	}
	t.Cleanup(func() { d.Close() })

	created, err := d.CreateTaskWithOptions("budget round-trip", "goal", TaskCreateOptions{
		BudgetTokens: 60_000, BudgetTurns: 5,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cleanupErr(t, "budget task", d.DeleteTask(created.ID)) })
	if created.BudgetTokens != 60_000 || created.BudgetTurns != 5 {
		t.Fatalf("created task budget = %d/%d, want 60000/5", created.BudgetTokens, created.BudgetTurns)
	}

	got, err := d.GetTask(created.ID)
	if err != nil || got == nil {
		t.Fatalf("GetTask: %v", err)
	}
	if got.BudgetTokens != 60_000 || got.BudgetTurns != 5 {
		t.Fatalf("read back budget = %d/%d, want 60000/5", got.BudgetTokens, got.BudgetTurns)
	}

	// The default stays "inherit the instance setting", and a negative cap is
	// clamped to it instead of storing a nonsense value.
	plain, err := d.CreateTask("no budget", "goal", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cleanupErr(t, "plain task", d.DeleteTask(plain.ID)) })
	if plain.BudgetTokens != 0 || plain.BudgetTurns != 0 {
		t.Fatalf("default budget = %d/%d, want 0/0 (inherit)", plain.BudgetTokens, plain.BudgetTurns)
	}
	clamped, err := d.CreateTaskWithOptions("negative budget", "goal", TaskCreateOptions{
		BudgetTokens: -1, BudgetTurns: -3,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cleanupErr(t, "clamped task", d.DeleteTask(clamped.ID)) })
	if clamped.BudgetTokens != 0 || clamped.BudgetTurns != 0 {
		t.Fatalf("negative budget = %d/%d, want 0/0", clamped.BudgetTokens, clamped.BudgetTurns)
	}
}
