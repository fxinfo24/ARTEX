package agent

import (
	"errors"
	"testing"
	"time"
)

// A provider refusing on a window that only reopens at a named reset (the daily
// budget) must park background compaction: retrying each cold block, and then
// each round, spends the closed window for nothing until midnight.
func TestCompactorParksOnARefusalWindowAndNeverShortensIt(t *testing.T) {
	c := NewCompactor(nil, "test-model")
	if c.held() {
		t.Fatal("a fresh compactor must not be parked")
	}
	until := time.Now().Add(9 * time.Hour)
	c.SetHoldClassifier(func(error) (time.Time, bool) { return until, true })
	if !c.parkIfRefused(7, errors.New("refused")) {
		t.Fatal("a refusal naming a window must park compaction")
	}
	if !c.held() {
		t.Fatal("compaction is not parked after a refusal named a window")
	}
	// A later refusal for an earlier window must not shorten the hold.
	c.SetHoldClassifier(func(error) (time.Time, bool) { return until.Add(-time.Hour), true })
	c.parkIfRefused(7, errors.New("refused again"))
	c.mu.Lock()
	held := c.deniedUntil
	c.mu.Unlock()
	if !held.Equal(until) {
		t.Fatalf("hold moved to %v, want it kept at %v", held, until)
	}
}

func TestCompactorIgnoresFailuresThatNameNoWindow(t *testing.T) {
	c := NewCompactor(nil, "test-model")
	c.SetHoldClassifier(func(error) (time.Time, bool) { return time.Time{}, false })
	if c.parkIfRefused(7, errors.New("openai: status 502: bad gateway")) {
		t.Fatal("an ordinary failure must not park compaction")
	}
	if c.held() {
		t.Fatal("compaction parked on an ordinary failure")
	}
	unwired := NewCompactor(nil, "test-model") // no classifier: every failure is ordinary
	if unwired.parkIfRefused(7, errors.New("openai: status 429: daily")) || unwired.held() {
		t.Fatal("an unwired compactor must never park")
	}
}

// The hold is a deadline, not a latch: once the window reopens, compaction is
// allowed to run again on the next planner round.
func TestCompactorResumesAfterTheHoldWindow(t *testing.T) {
	c := NewCompactor(nil, "test-model")
	c.SetHoldClassifier(func(error) (time.Time, bool) { return time.Now().Add(-time.Second), true })
	c.parkIfRefused(7, errors.New("refused"))
	if c.held() {
		t.Fatal("a hold whose window already passed must not park compaction")
	}
}
