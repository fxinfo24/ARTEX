package server

import (
	"testing"
	"time"
)

// A user pause suspends the timeout clock. Settlement is ARTEX deciding the run is
// over; doing that to a task the operator deliberately parked turns the pause into
// a timeout — and a task parked overnight always loses that race.
func TestPausedTaskIsNeverSettledByItsDeadline(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	past := now.Add(-6 * time.Hour).Unix()

	step := planDeadlineStep(past, now, true)
	if step.settle {
		t.Fatal("a paused task past its deadline was settled: pause must suspend the timeout clock")
	}
	if step.wait != deadlinePausedPoll {
		t.Fatalf("paused wait = %s, want %s", step.wait, deadlinePausedPoll)
	}

	// Non-vacuity: the same deadline on a running task does settle, so the paused
	// branch above is doing real work rather than matching every input.
	if step := planDeadlineStep(past, now, false); !step.settle {
		t.Fatal("a running task past its deadline must be settled")
	}
}

func TestPlanDeadlineStep(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	cases := []struct {
		name     string
		deadline int64
		paused   bool
		settle   bool
		wait     time.Duration
	}{
		{"unstamped", 0, false, false, deadlinePollInterval},
		{"near deadline", now.Add(20 * time.Second).Unix(), false, false, 20 * time.Second},
		{"far deadline caps the sleep", now.Add(2 * time.Hour).Unix(), false, false, deadlineMaxSleep},
		{"exactly at deadline", now.Unix(), false, true, 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			step := planDeadlineStep(c.deadline, now, c.paused)
			if step.settle != c.settle {
				t.Fatalf("settle = %v, want %v", step.settle, c.settle)
			}
			if step.wait != c.wait {
				t.Fatalf("wait = %s, want %s", step.wait, c.wait)
			}
		})
	}
}

// Resuming must pick up the deadline admission just credited (paused interval added
// back to deadline_at). The in-process copy is what the coordinator reads, so a
// stale one settles the task early by exactly the time it was parked.
func TestResumeRefreshesCreditedDeadline(t *testing.T) {
	e := NewEngine(nil)
	task := &Task{ID: "9"}
	base := time.Unix(1_800_000_000, 0).Unix()
	task.updateLifecycle(func(s *taskLifecycleState) { s.DeadlineAt = base })
	e.deadline.Store(task.ID, base) // stamped this session, before the pause

	pauseLen := int64((14 * time.Hour) / time.Second)
	task.updateLifecycle(func(s *taskLifecycleState) { s.DeadlineAt = base + pauseLen })
	e.paused.Store(task.ID, true)
	e.Resume(task)

	if got, want := e.taskDeadline(task), base+pauseLen; got != want {
		t.Fatalf("deadline after resume = %d, want %d (the paused interval must be credited)", got, want)
	}
}

// An un-stamped task (deadline 0: revived run, no real call yet) must not write a
// zero into the cache, or taskDeadline would report "no deadline" instead of letting
// the first real call stamp one.
func TestResumeLeavesUnstampedDeadlineAlone(t *testing.T) {
	e := NewEngine(nil)
	task := &Task{ID: "10"}
	stamp := time.Unix(1_800_000_000, 0).Unix()
	e.deadline.Store(task.ID, stamp)
	e.paused.Store(task.ID, true)
	e.Resume(task)

	if got := e.taskDeadline(task); got != stamp {
		t.Fatalf("deadline = %d, want the untouched stamp %d", got, stamp)
	}
}
