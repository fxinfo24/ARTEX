package server

import (
	"context"
	"errors"
	"iter"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Autumn-27/norma/llm"
)

// The refusal a real task run hit on the free tier, verbatim enough: the limit
// and the reset live in the JSON body and only appear after a request is refused.
const freeTierRefusal = `openai: status 429: {"error":{"message":"Rate limit exceeded: free-models-per-min. ",` +
	`"code":429,"metadata":{"headers":{"X-RateLimit-Limit":"600","X-RateLimit-Remaining":"0",` +
	`"X-RateLimit-Reset":"%s"},"limit_source":"openrouter_free_tier_per_minute"}}`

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

func TestPacerLearnsTheLimitFromARefusalAndSpacesCalls(t *testing.T) {
	p := newLLMPacer()
	if err := p.wait(context.Background(), "profile 1"); err != nil { // first call goes out
		t.Fatal(err)
	}
	// 600 requests/minute keeps the test fast while exercising the arithmetic.
	p.observe("profile 1", errors.New(strings.Replace(freeTierRefusal, "%s", resetMs(time.Now()), 1)))

	p.mu.Lock()
	interval := p.byKey["profile 1"].interval
	p.mu.Unlock()
	if interval <= 0 || interval > 120*time.Millisecond {
		t.Fatalf("learned interval = %v, want 60s/600 with margin", interval)
	}
	start := time.Now()
	if err := p.wait(context.Background(), "profile 1"); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(start); elapsed < interval/2 {
		t.Fatalf("second call started after %v, want at least ~%v", elapsed, interval)
	}
}

func TestPacerWaitsForTheNamedResetWindow(t *testing.T) {
	p := newLLMPacer()
	reset := time.Now().Add(150 * time.Millisecond)
	p.observe("profile 1", errors.New(strings.Replace(freeTierRefusal, "%s", resetMs(reset), 1)))

	start := time.Now()
	if err := p.wait(context.Background(), "profile 1"); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(start); elapsed < 150*time.Millisecond {
		t.Fatalf("call after a reset refusal started after %v, want it to wait out the window", elapsed)
	}
}

// A refusal without numbers must not be read as a limit: a 5xx, or a 429 from a
// provider that names no budget, leaves pacing alone.
func TestPacerOnlyReadsRateLimitRefusals(t *testing.T) {
	for _, msg := range []string{
		`openai: status 500: {"error":{"message":"internal"}}`,
		`anthropic: status 529 overloaded_error`,
	} {
		if limit, reset, ok := paceFromMessage(msg); ok {
			t.Fatalf("%q parsed as a rate limit (limit=%v reset=%v)", msg, limit, reset)
		}
	}
	limit, reset, ok := paceFromMessage(strings.Replace(freeTierRefusal, "%s", resetMs(time.Now()), 1))
	if !ok || limit != 600 || reset.IsZero() {
		t.Fatalf("rate-limit refusal parsed as limit=%v reset=%v ok=%v", limit, reset, ok)
	}
}

func TestPacedProviderSpacesConcurrentCallsAndRecordsTheRefusal(t *testing.T) {
	p := newLLMPacer()
	fake := &scriptedProvider{errors: []error{errors.New(strings.Replace(freeTierRefusal, "%s", resetMs(time.Now()), 1))}}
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
	// The refusal named a limit, so two concurrent calls cannot have started at
	// the same moment: the second waited for the first one's slot.
	if gap := got[0].Sub(got[1]); gap > -5*time.Millisecond && gap < 5*time.Millisecond {
		t.Fatalf("concurrent calls started together (%v apart) after a learned limit", gap)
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

func resetMs(at time.Time) string {
	return strconv.FormatInt(at.UnixMilli(), 10)
}
