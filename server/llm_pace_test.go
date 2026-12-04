package server

import (
	"context"
	"errors"
	"iter"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/Autumn-27/norma/llm"
)

// refusalText rebuilds the 429 body this provider actually returns: the window it
// counted against (limit_source), the budget, and the reset.
func refusalText(source string, limit int, reset time.Time) string {
	return `openai: status 429: {"error":{"message":"Rate limit exceeded: ` + source + `. ",` +
		`"code":429,"metadata":{"headers":{"X-RateLimit-Limit":"` + strconv.Itoa(limit) +
		`","X-RateLimit-Remaining":"0","X-RateLimit-Reset":"` + strconv.FormatInt(reset.UnixMilli(), 10) +
		`"},"limit_source":"` + source + `"}}`
}

func perMinuteRefusal(limit int, reset time.Time) string {
	return refusalText("openrouter_free_tier_per_minute", limit, reset)
}

// dailyRefusal is the shape captured from the live endpoint on 2026-12-04: 1000
// requests a day, reset at the day boundary. Its numbers must not become cadence.
func dailyRefusal() string {
	return refusalText("openrouter_free_tier_daily", 1000, time.Now().Add(9*time.Hour))
}

func TestPacerIgnoresCallsUntilALimitIsKnown(t *testing.T) {
	p := newLLMPacer()
	start := time.Now()
	for range 3 {
		if err := p.wait(context.Background(), "profile 1"); err != nil {
			t.Fatal(err)
		}
	}
	if elapsed := time.Since(start); elapsed > 100*time.Millisecond {
		t.Fatalf("paced %v without a learned limit; nothing should wait", elapsed)
	}
}

func TestPacerLearnsThePerMinuteLimitAndSpacesCalls(t *testing.T) {
	p := newLLMPacer()
	if err := p.wait(context.Background(), "profile 1"); err != nil { // first call goes out
		t.Fatal(err)
	}
	p.observe("profile 1", errors.New(perMinuteRefusal(20, time.Now().Add(2*time.Second))))

	p.mu.Lock()
	interval := p.byKey["profile 1"].interval
	p.mu.Unlock()
	if interval < 3*time.Second || interval > 3500*time.Millisecond {
		t.Fatalf("learned interval = %v, want ~3150ms for 20 requests/minute", interval)
	}
	// The reset (2s out) is nearer than one interval, so the first call goes at
	// the reset and the cadence binds from there on.
	start := time.Now()
	if err := p.wait(context.Background(), "profile 1"); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(start); elapsed < 1900*time.Millisecond {
		t.Fatalf("call after the refusal started after %v, want it held until the reset", elapsed)
	}
	start = time.Now()
	if err := p.wait(context.Background(), "profile 1"); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(start); elapsed < 3*time.Second {
		t.Fatalf("next call started after %v, want it spaced ~%v", elapsed, interval)
	}
}

func TestPacerSchedulesPastThePerMinuteReset(t *testing.T) {
	p := newLLMPacer()
	reset := time.Now().Add(150 * time.Millisecond)
	p.observe("profile 1", errors.New(perMinuteRefusal(20, reset)))

	p.mu.Lock()
	next := p.byKey["profile 1"].next
	p.mu.Unlock()
	if next.Before(reset) {
		t.Fatalf("next call scheduled at %v, before the reset at %v", next, reset)
	}
}

// The daily refusal carries a limit and a reset too. Using them would space calls
// 63ms apart and park every task until midnight, so it must not be paced at all.
func TestPacerRefusesToPaceTheDailyWindow(t *testing.T) {
	p := newLLMPacer()
	p.observe("profile 1", errors.New(dailyRefusal()))

	p.mu.Lock()
	st := p.byKey["profile 1"]
	p.mu.Unlock()
	if st != nil && (st.interval != 0 || !st.next.IsZero()) {
		t.Fatalf("daily refusal produced a schedule (interval %v, next %v)", st.interval, st.next)
	}
	start := time.Now()
	if err := p.wait(context.Background(), "profile 1"); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(start); elapsed > 100*time.Millisecond {
		t.Fatalf("daily refusal blocked a call for %v", elapsed)
	}
}

// A refusal without a window must not be read as a limit: a 5xx, or a 429 from a
// provider that names no numbers, leaves pacing alone.
func TestPacerOnlyReadsPaceableRefusals(t *testing.T) {
	for _, msg := range []string{
		`openai: status 500: {"error":{"message":"internal"}}`,
		`anthropic: status 529 overloaded_error`,
		`openai: status 429: {"error":{"message":"too many requests","code":429}}`,
		dailyRefusal(),
	} {
		if limit, reset, ok := paceFromMessage(msg); ok {
			t.Fatalf("%q parsed as a paceable refusal (limit=%v reset=%v)", msg, limit, reset)
		}
	}
	limit, reset, ok := paceFromMessage(perMinuteRefusal(20, time.Now()))
	if !ok || limit != 20 || reset.IsZero() {
		t.Fatalf("per-minute refusal parsed as limit=%v reset=%v ok=%v", limit, reset, ok)
	}
}

func TestPacedProviderSpacesConcurrentCallsAndRecordsTheRefusal(t *testing.T) {
	p := newLLMPacer()
	fake := &scriptedProvider{errors: []error{errors.New(perMinuteRefusal(60, time.Now()))}}
	paced := pacedProvider{inner: fake, pace: p, key: "profile 7"}

	ctx := context.Background()
	if _, _, _, err := paced.Complete(ctx, llm.CompletionRequest{}); err == nil {
		t.Fatal("first call should surface the refusal")
	}
	var wg sync.WaitGroup
	starts := make(chan time.Time, 2)
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, _, _, err := paced.Complete(ctx, llm.CompletionRequest{}); err != nil {
				t.Errorf("call failed: %v", err)
			}
			starts <- time.Now()
		}()
	}
	wg.Wait()
	close(starts)
	var got []time.Time
	for at := range starts {
		got = append(got, at)
	}
	// 60 requests/minute: the second concurrent call cannot start with the first.
	if gap := got[0].Sub(got[1]); gap > -500*time.Millisecond && gap < 500*time.Millisecond {
		t.Fatalf("concurrent calls started %v apart after a learned limit", gap)
	}
}

// scriptedProvider returns scripted errors before succeeding.
type scriptedProvider struct {
	mu     sync.Mutex
	errors []error
}

func (s *scriptedProvider) next() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.errors) == 0 {
		return nil
	}
	err := s.errors[0]
	s.errors = s.errors[1:]
	return err
}

func (s *scriptedProvider) Stream(context.Context, llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	return func(yield func(llm.StreamEvent, error) bool) {
		if err := s.next(); err != nil {
			yield(llm.StreamEvent{}, err)
		}
	}
}

func (s *scriptedProvider) Complete(context.Context, llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	if err := s.next(); err != nil {
		return llm.Message{}, "", llm.Usage{}, err
	}
	return llm.Message{}, "", llm.Usage{}, nil
}
