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

	"github.com/fxinfo24/ARTEX/agent"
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

func newTestPacer() *llmPacer { return newLLMPacer(nil, nil) }

const testBudget = "openrouter.ai/aaaa1111"

func TestPacerIgnoresCallsUntilALimitIsKnown(t *testing.T) {
	p := newTestPacer()
	start := time.Now()
	for range 3 {
		if err := p.wait(context.Background(), testBudget); err != nil {
			t.Fatal(err)
		}
	}
	if elapsed := time.Since(start); elapsed > 100*time.Millisecond {
		t.Fatalf("paced %v without a learned limit; nothing should wait", elapsed)
	}
}

func TestPacerLearnsThePerMinuteLimitAndSpacesCalls(t *testing.T) {
	p := newTestPacer()
	if err := p.wait(context.Background(), testBudget); err != nil { // first call goes out
		t.Fatal(err)
	}
	p.observe(testBudget, errors.New(perMinuteRefusal(20, time.Now().Add(2*time.Second))))

	if interval := p.intervalFor(testBudget); interval < 3*time.Second || interval > 3500*time.Millisecond {
		t.Fatalf("learned interval = %v, want ~3150ms for 20 requests/minute", interval)
	}
	// The reset (2s out) is nearer than one interval, so the first call goes at
	// the reset and the cadence binds from there on.
	start := time.Now()
	if err := p.wait(context.Background(), testBudget); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(start); elapsed < 1900*time.Millisecond {
		t.Fatalf("call after the refusal started after %v, want it held until the reset", elapsed)
	}
	start = time.Now()
	if err := p.wait(context.Background(), testBudget); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(start); elapsed < 3*time.Second {
		t.Fatalf("next call started after %v, want it spaced ~3.15s", elapsed)
	}
}

func TestPacerSchedulesPastThePerMinuteReset(t *testing.T) {
	p := newTestPacer()
	reset := time.Now().Add(150 * time.Millisecond)
	p.observe(testBudget, errors.New(perMinuteRefusal(20, reset)))

	p.mu.Lock()
	next := p.byKey[testBudget].next
	p.mu.Unlock()
	if next.Before(reset) {
		t.Fatalf("next call scheduled at %v, before the reset at %v", next, reset)
	}
}

// The daily refusal carries a limit and a reset too. Using them would space calls
// 63ms apart and park every task until midnight, so it must not be paced at all.
func TestPacerRefusesToPaceTheDailyWindow(t *testing.T) {
	p := newTestPacer()
	p.observe(testBudget, errors.New(dailyRefusal()))

	p.mu.Lock()
	st := p.byKey[testBudget]
	p.mu.Unlock()
	if st != nil && (st.interval != 0 || !st.next.IsZero()) {
		t.Fatalf("daily refusal produced a schedule (interval %v, next %v)", st.interval, st.next)
	}
	if rpm := p.knownLimit(testBudget); rpm != 0 {
		t.Fatalf("daily refusal reported a paceable limit (%v/min)", rpm)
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

// A provider counts requests per credential: profiles saved with one key draw on
// one allowance, so they must land on one schedule (and the key must not leak).
func TestPaceIdentityGroupsProfilesByCredential(t *testing.T) {
	const base = "https://openrouter.ai/api/v1"
	a := paceIdentity(base, "sk-or-v1-same")
	b := paceIdentity(base, "sk-or-v1-same")
	c := paceIdentity(base, "sk-or-v1-other")
	d := paceIdentity("https://api.anthropic.com", "sk-or-v1-same")
	if a != b {
		t.Fatalf("same credential produced different budgets: %s vs %s", a, b)
	}
	if a == c || a == d {
		t.Fatalf("different credentials collided on %s (other key %s, other host %s)", a, c, d)
	}
	if strings.Contains(a, "sk-or-v1") || strings.Contains(a, "api/v1") {
		t.Fatalf("budget key leaks the credential or path: %s", a)
	}
}

func TestPacerSeedsADeclaredRate(t *testing.T) {
	p := newTestPacer()
	p.seed(testBudget, 20)
	start := time.Now()
	if err := p.wait(context.Background(), testBudget); err != nil {
		t.Fatal(err)
	}
	// First call under a seed still goes out immediately (the slot is free now).
	if elapsed := time.Since(start); elapsed > 100*time.Millisecond {
		t.Fatalf("first call under a seeded rate waited %v", elapsed)
	}
	start = time.Now()
	if err := p.wait(context.Background(), testBudget); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(start); elapsed < 3*time.Second {
		t.Fatalf("second call started after %v, want it spaced ~3.15s", elapsed)
	}
}

func TestPacerRemembersALimitAcrossRestarts(t *testing.T) {
	var saved float64
	save := func(key string, rpm float64) { saved = rpm }
	p := newTestPacer()
	p.save = save
	p.observe(testBudget, errors.New(perMinuteRefusal(20, time.Now())))
	if saved != 20 {
		t.Fatalf("learned limit saved as %v, want 20", saved)
	}

	loads := 0
	restarted := newLLMPacer(func(key string) (float64, bool) {
		loads++
		return saved, key == testBudget
	}, nil)
	for range 2 {
		if rpm := restarted.knownLimit(testBudget); rpm != 20 {
			t.Fatalf("restarted pacer reported %v/min, want 20 from settings", rpm)
		}
	}
	if loads != 1 {
		t.Fatalf("persistence read %d times, want once per budget", loads)
	}
	if interval := restarted.intervalFor(testBudget); interval < 3*time.Second {
		t.Fatalf("restarted pacer interval = %v, want it already paced", interval)
	}
}

// Once a cadence is in force, the library's blind pre-stream retries must be off:
// a retry 500ms later spends the same per-minute window again.
func TestPreparePaceTurnsProviderRetriesOff(t *testing.T) {
	s := &Server{llmPace: newTestPacer()}
	cfg := agent.Config{APIKey: "sk-or-v1-k", RatePerMinute: 20}
	key := s.preparePace(&cfg)
	if key != paceIdentity(cfg.BaseURL, cfg.APIKey) {
		t.Fatalf("preparePace key = %q", key)
	}
	if cfg.Retry.ConnectAttempts != -1 {
		t.Fatalf("ConnectAttempts = %d, want -1 (disabled) once paced", cfg.Retry.ConnectAttempts)
	}

	unknown := agent.Config{APIKey: "sk-or-v1-unpaced"}
	if got := s.preparePace(&unknown); got == "" {
		t.Fatal("preparePace returned no budget key")
	}
	if unknown.Retry.ConnectAttempts != 0 {
		t.Fatalf("unpaced profile had retries changed to %d", unknown.Retry.ConnectAttempts)
	}
}

func TestPacedProviderSpacesConcurrentCallsAndRecordsTheRefusal(t *testing.T) {
	p := newTestPacer()
	fake := &scriptedProvider{errors: []error{errors.New(perMinuteRefusal(60, time.Now()))}}
	paced := pacedProvider{inner: fake, pace: p, key: testBudget}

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

// The learned limit must survive a restart: without persistence every process
// pays one fresh refusal to relearn what the provider already said.
func TestPacedLimitIsRememberedInSettings(t *testing.T) {
	skipWithoutDSN(t)
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	key := paceIdentity("https://openrouter.ai/api/v1", "sk-or-v1-persist")
	t.Cleanup(func() {
		_, _ = m.pg.Exec(`DELETE FROM settings WHERE key=$1`, paceKeySetting(key))
		m.Close()
	})

	s := &Server{m: m}
	s.llmPace = newLLMPacer(s.loadPacedLimit, s.savePacedLimit)
	if _, ok := s.loadPacedLimit(key); ok {
		t.Fatal("a fresh budget already had a stored cadence")
	}
	s.llmPace.observe(key, errors.New(perMinuteRefusal(20, time.Now())))

	rpm, ok := s.loadPacedLimit(key)
	if !ok || rpm != 20 {
		t.Fatalf("stored cadence = %v (ok=%v), want 20", rpm, ok)
	}

	// A pacer built the way startup builds one must come up already paced.
	restarted := newLLMPacer(s.loadPacedLimit, s.savePacedLimit)
	if got := restarted.knownLimit(key); got != 20 {
		t.Fatalf("restarted pacer started at %v requests/minute, want 20", got)
	}
	if interval := restarted.intervalFor(key); interval < 3*time.Second {
		t.Fatalf("restarted interval = %v, want ~3.15s before the first call", interval)
	}
}
