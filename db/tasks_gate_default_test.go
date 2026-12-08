package db

import "testing"

// The target gate is on unless a caller turns it off. Tasks created before this
// default changed keep whatever their row says, which is why the column is read
// back rather than the option inferred.
func TestCreateTaskTargetGateDefaultsOn(t *testing.T) {
	id := func(task *Task) int64 { return task.ID }
	d := notifyTestDB(t)
	off, on := false, true
	cases := []struct {
		name string
		opt  *bool
		want bool
	}{
		{"omitted", nil, true},
		{"explicit false", &off, false},
		{"explicit true", &on, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			created, err := d.CreateTaskWithOptions("gate default", "prove the default", TaskCreateOptions{TargetGate: tc.opt})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = d.DeleteTask(id(created)) })
			if created.TargetGate != tc.want {
				t.Fatalf("created gate=%v, want %v", created.TargetGate, tc.want)
			}
			// Reload from the row: the default must survive a round trip.
			got, err := d.GetTask(id(created))
			if err != nil {
				t.Fatal(err)
			}
			if got.TargetGate != tc.want {
				t.Fatalf("stored gate=%v, want %v", got.TargetGate, tc.want)
			}
			// An unrelated metadata change does not disturb the gate.
			if _, err := d.UpdateTask(id(created), TaskPatch{Pinned: &on}); err != nil {
				t.Fatal(err)
			}
			got, err = d.GetTask(id(created))
			if err != nil {
				t.Fatal(err)
			}
			if got.TargetGate != tc.want {
				t.Fatalf("gate changed by an unrelated patch: %v, want %v", got.TargetGate, tc.want)
			}
		})
	}
}
