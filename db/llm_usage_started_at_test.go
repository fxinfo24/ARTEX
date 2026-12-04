package db

import (
	"testing"
	"time"
)

// The ledger used to record only when a call finished (ts) and how long it took
// (latency_ms), so the request start was recoverable only as ts - latency_ms.
// Migration 0020 adds started_at; every row that predates it must be backfilled
// with exactly that value, because a gap measured on the wrong column is what made
// a correct pacing schedule look like it fired early.
func TestStartedAtMigrationBackfillsExistingRows(t *testing.T) {
	dsn := scratchDSN(t, "startedat")

	// 0001 + 0002 only: the schema as it stood before started_at existed.
	d, err := openWithMigrations(dsn, withEmbedded(t, nil))
	if err != nil {
		t.Fatalf("open pre-0020 schema: %v", err)
	}
	for _, q := range []string{
		`INSERT INTO llm_usage(model, status, ts, latency_ms)
		 VALUES ('pre', 'ok', '2026-12-04 10:00:00+00', 4200)`,
		`INSERT INTO llm_usage(model, status, ts, latency_ms)
		 VALUES ('pre', 'error', '2026-12-04 10:00:03.15+00', 12)`,
		// A row with no latency recorded: the backfill must not move it.
		`INSERT INTO llm_usage(model, status, ts, latency_ms)
		 VALUES ('pre', 'ok', '2026-12-04 10:00:06.3+00', NULL)`,
	} {
		if _, err := d.Exec(q); err != nil {
			d.Close()
			t.Fatalf("%s: %v", q, err)
		}
	}
	d.Close()

	d, err = Open(dsn)
	if err != nil {
		t.Fatalf("open with 0020: %v", err)
	}
	defer d.Close()

	rows, err := d.Query(`SELECT model, EXTRACT(epoch FROM ts - started_at), COALESCE(latency_ms, -1)
		FROM llm_usage ORDER BY ts`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var n int
	for rows.Next() {
		var model string
		var behindBy float64
		var latency int
		if err := rows.Scan(&model, &behindBy, &latency); err != nil {
			t.Fatal(err)
		}
		n++
		want := float64(latency) / 1000
		if latency < 0 {
			want = 0
		}
		if diff := behindBy - want; diff > 0.001 || diff < -0.001 {
			t.Errorf("row %d: started_at is %.3fs before ts, want %.3fs (latency %dms)", n, behindBy, want, latency)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if n != 3 {
		t.Fatalf("checked %d rows, want 3", n)
	}

	// The column is deliberately nullable: an archive written before it existed
	// restores through json_populate_recordset, which inserts NULL for the absent
	// key instead of the SQL default, and a NOT NULL column would reject the whole
	// restore.
	var nullable string
	if err := d.QueryRow(`SELECT is_nullable FROM information_schema.columns
		WHERE table_name='llm_usage' AND column_name='started_at'`).Scan(&nullable); err != nil {
		t.Fatal(err)
	}
	if nullable != "YES" {
		t.Errorf("started_at is_nullable = %q, want YES so older archives still restore", nullable)
	}
}

// New rows carry the request start the recorder saw, so the spacing between two
// calls is readable from the ledger without reconstructing it from ts and latency.
func TestInsertLLMUsageRecordsTheRequestStart(t *testing.T) {
	dsn := scratchDSN(t, "startedatinsert")
	d, err := Open(dsn)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer d.Close()

	start := time.Date(2026, 12, 4, 11, 22, 33, 250_000_000, time.UTC)
	if err := d.InsertLLMUsage(&LLMUsage{
		Model: "m", Status: "ok", StartedAt: start, LatencyMs: 1500,
	}); err != nil {
		t.Fatal(err)
	}
	var got time.Time
	var gap float64
	if err := d.QueryRow(`SELECT started_at, EXTRACT(epoch FROM ts - started_at) FROM llm_usage`).Scan(&got, &gap); err != nil {
		t.Fatal(err)
	}
	if !got.Equal(start) {
		t.Errorf("started_at = %s, want %s", got.Format(time.RFC3339Nano), start.Format(time.RFC3339Nano))
	}
	if gap < 0 {
		t.Errorf("ts is %0.3fs before started_at, want at or after it", -gap)
	}
}
