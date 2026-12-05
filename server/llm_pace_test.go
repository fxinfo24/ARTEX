package server

import (
	"context"
	"errors"
	"iter"
	"math"
	"os"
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

// The live ledger showed one pair of calls 3.064s apart under a 3.15s cadence: a
// caller reached the provider later than the slot it was handed, and the schedule
// only knew about the slot. The spacing must be measured from the call that left.
func TestPacerMeasuresSpacingFromTheActualStart(t *testing.T) {
	p := newTestPacer()
	p.seed(testBudget, 600, "test") // 100ms a call, widened by the margin
	interval := p.intervalFor(testBudget)

	if err := p.wait(context.Background(), testBudget); err != nil {
		t.Fatal(err)
	}
	// The call reaches the provider a while after its slot: a slow wake-up must
	// not shrink the gap to the next call.
	time.Sleep(3 * interval / 5)
	p.started(testBudget, time.Now())

	start := time.Now()
	if err := p.wait(context.Background(), testBudget); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(start); elapsed < interval-interval/10 {
		t.Fatalf("next call started %v after the late one, want it spaced %v from the start that left", elapsed, interval)
	}
}

// A caller already asleep for its slot must re-check after an earlier call starts
// late: otherwise it wakes at the old instant and starts inside the window.
func TestPacerHoldsAWaitingCallerWhenAnEarlierCallStartsLate(t *testing.T) {
	p := newTestPacer()
	p.seed(testBudget, 600, "test")
	interval := p.intervalFor(testBudget)

	if err := p.wait(context.Background(), testBudget); err != nil {
		t.Fatal(err)
	}
	at := make(chan time.Time, 1)
	go func() {
		if err := p.wait(context.Background(), testBudget); err != nil {
			t.Error(err)
		}
		at <- time.Now()
	}()
	time.Sleep(interval / 3)
	startedAt := time.Now()
	p.started(testBudget, startedAt)

	select {
	case woke := <-at:
		if gap := woke.Sub(startedAt); gap < interval*9/10 {
			t.Fatalf("waiting call started %v after the late one, want the full %v", gap, interval)
		}
	case <-time.After(5 * interval):
		t.Fatal("waiting call never started")
	}
}

// loadRecordedTimeline reads the start offsets (ms) of the 232 calls recorded on
// the live stack between 09:09:15Z and 09:36:26Z on 2026-12-05.
func loadRecordedTimeline(t *testing.T) []int64 {
	t.Helper()
	raw, err := os.ReadFile("testdata/pacing-timeline-2026-12-05.txt")
	if err != nil {
		t.Fatalf("read timeline: %v", err)
	}
	var out []int64
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		n, err := strconv.ParseInt(line, 10, 64)
		if err != nil {
			t.Fatalf("bad timeline line %q: %v", line, err)
		}
		out = append(out, n)
	}
	if len(out) < 200 {
		t.Fatalf("timeline has %d offsets, want the recorded 232", len(out))
	}
	return out
}

// The live ledger's 231 gaps had one pair 3.064s apart under a 3.15s cadence, and
// that pair is in this file. Replaying the recorded arrivals, the pacer must never
// release two calls closer than 3.1s: the 3.064s entry is pushed out to the full
// interval instead of being repeated.
func TestPacerReplaysTheRecordedTimeline(t *testing.T) {
	p := newTestPacer()
	p.seed(testBudget, 20, "recorded cadence") // 3.15s, the interval the ledger shows
	interval := p.intervalFor(testBudget)
	if interval != 3150*time.Millisecond {
		t.Fatalf("interval = %v, want 3150ms", interval)
	}

	base := time.Date(2026, 12, 5, 9, 9, 15, 0, time.UTC)
	var released []time.Time
	pushed := 0
	for _, off := range loadRecordedTimeline(t) {
		// The caller arrives when the recorded call started; when the slot is not
		// free it waits, exactly as wait() does.
		now := base.Add(time.Duration(off) * time.Millisecond)
		for {
			at, ok := p.claim(testBudget, now)
			if ok {
				if now.Sub(base) > time.Duration(off)*time.Millisecond {
					pushed++
				}
				p.started(testBudget, now)
				released = append(released, now)
				break
			}
			now = at
		}
	}

	if len(released) != len(loadRecordedTimeline(t)) {
		t.Fatalf("released %d of %d calls", len(released), len(loadRecordedTimeline(t)))
	}
	if pushed == 0 {
		t.Fatal("no arrival was held back: the replay reproduced the schedule it was meant to fix")
	}
	min := time.Duration(math.MaxInt64)
	for i := 1; i < len(released); i++ {
		gap := released[i].Sub(released[i-1])
		if gap < 3100*time.Millisecond {
			t.Fatalf("call %d started %v after the previous one, under the 3.1s bar (recorded gap was %v)",
				i, gap, time.Duration(loadRecordedTimeline(t)[i]-loadRecordedTimeline(t)[i-1])*time.Millisecond)
		}
		min = minDur(min, gap)
	}
	if min < interval {
		t.Fatalf("smallest gap %v, want at least the %v interval", min, interval)
	}
	t.Logf("replayed %d recorded calls: smallest gap %v, %d arrival(s) held back", len(released), min, pushed)

	// The pair the ledger flagged, with its measured numbers: the planner call of
	// 09:09:28.456 left 86ms after its slot, the compactor arrived 3.064s later
	// and the old schedule let it start there. It must now wait out the interval
	// from the start that left.
	q := newTestPacer()
	q.seed(testBudget, 20, "recorded cadence")
	const lateness = 86 * time.Millisecond
	t0 := base
	if _, ok := q.claim(testBudget, t0); !ok {
		t.Fatal("first call was not free to start")
	}
	q.started(testBudget, t0.Add(lateness))
	at, ok := q.claim(testBudget, t0.Add(3064*time.Millisecond))
	if ok {
		t.Fatal("the recorded 3.064s arrival started immediately: the flagged pair can still occur")
	}
	if want := t0.Add(lateness + interval); !at.Equal(want) {
		t.Fatalf("the 3.064s arrival must wait for %v, got %v", want.Sub(t0), at.Sub(t0))
	}
}

func minDur(a, b time.Duration) time.Duration {
	if a < b {
		return a
	}
	return b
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
	p.seed(testBudget, 20, "test")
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

// A :free model carries the documented 20/minute allowance, so pacing starts
// before the first call instead of after the first refusal. A paid model gets
// nothing: no documentation, no guess.
func TestPreparePaceSeedsTheDocumentedFreeTierLimit(t *testing.T) {
	s := &Server{llmPace: newTestPacer()}
	free := agent.Config{APIKey: "sk-or-v1-k", Model: "nvidia/nemotron-3.5-lightning:free"}
	key, retry := s.preparePace(&free)
	if key != paceIdentity(free.BaseURL, free.APIKey) {
		t.Fatalf("preparePace key = %q", key)
	}
	if got := s.llmPace.knownLimit(key); got != 20 {
		t.Fatalf("free model seeded at %v requests/minute, want 20", got)
	}
	if interval := s.llmPace.intervalFor(key); interval < 3*time.Second {
		t.Fatalf("free model interval = %v, want ~3.15s", interval)
	}
	if retry.attempts != 3 {
		t.Fatalf("default retry ladder = %d attempts, want the library default of 3", retry.attempts)
	}

	paid := agent.Config{APIKey: "sk-or-v1-paid", Model: "openai/gpt-5.1"}
	paidKey, _ := s.preparePace(&paid)
	if got := s.llmPace.knownLimit(paidKey); got != 0 {
		t.Fatalf("paid model seeded at %v requests/minute from no evidence", got)
	}

	// The library must not run a ladder of its own next to the wrapper's.
	cfg := agent.Config{}
	prepareInner(&cfg)
	if cfg.Retry.ConnectAttempts != -1 {
		t.Fatalf("prepareInner left the library retries at %d, want -1", cfg.Retry.ConnectAttempts)
	}
}

func TestRetryLadderFollowsTheProfilePolicy(t *testing.T) {
	cases := []struct {
		name string
		cfg  agent.RetryConfig
		want int
	}{
		{"default", agent.RetryConfig{}, 3},
		{"explicit", agent.RetryConfig{ConnectAttempts: 5}, 5},
		{"off", agent.RetryConfig{ConnectAttempts: -1}, 0},
	}
	for _, c := range cases {
		if got := paceRetryFromConfig(c.cfg).attempts; got != c.want {
			t.Fatalf("%s: attempts = %d, want %d", c.name, got, c.want)
		}
	}
	fixed := paceRetryFromConfig(agent.RetryConfig{ConnectAttempts: 2, ConnectInterval: 20 * time.Millisecond})
	if got := fixed.backoff(3); got != 20*time.Millisecond {
		t.Fatalf("fixed interval backoff = %v, want 20ms", got)
	}
	ladder := paceRetryFromConfig(agent.RetryConfig{})
	if got := ladder.backoff(2); got != 2*time.Second {
		t.Fatalf("ladder backoff(2) = %v, want 2s (the library's 0.5/1/2s)", got)
	}
}

func TestPacedProviderSpacesConcurrentCallsAndRecordsTheRefusal(t *testing.T) {
	p := newTestPacer()
	fake := &callsProvider{}
	paced := pacedProvider{inner: fake, pace: p, key: testBudget, retry: paceRetry{attempts: 3}}
	// The provider refuses once; the wrapper learns the cadence and replays.
	p.observe(testBudget, errors.New(perMinuteRefusal(60, time.Now())))

	ctx := context.Background()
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
		t.Fatalf("concurrent calls started %v apart after a known limit", gap)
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

// callsProvider counts attempts and returns scripted outcomes.
type callsProvider struct {
	mu      sync.Mutex
	calls   int
	results []error // per attempt; nil = success
	events  []llm.StreamEvent
	partial []bool // per attempt: deliver events before the error
}

func (c *callsProvider) next() (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := c.calls
	c.calls++
	if n < len(c.results) {
		return n, c.results[n]
	}
	return n, nil
}

func (c *callsProvider) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.calls
}

func (c *callsProvider) Stream(context.Context, llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	return func(yield func(llm.StreamEvent, error) bool) {
		n, err := c.next()
		if n < len(c.partial) && c.partial[n] {
			for _, ev := range c.events {
				if !yield(ev, nil) {
					return
				}
			}
		}
		if err != nil {
			yield(llm.StreamEvent{}, err)
			return
		}
		for _, ev := range c.events {
			if !yield(ev, nil) {
				return
			}
		}
	}
}

func (c *callsProvider) Complete(context.Context, llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	_, err := c.next()
	return llm.Message{}, "", llm.Usage{}, err
}

func drain(t *testing.T, seq iter.Seq2[llm.StreamEvent, error]) error {
	t.Helper()
	var last error
	for _, err := range seq {
		if err != nil {
			last = err
		}
	}
	return last
}

// A transient failure must still be retried now that the wrapper owns the
// ladder — the pacing change must not quietly remove resilience.
func TestWrapperRetriesTransientFailures(t *testing.T) {
	p := newTestPacer()
	fake := &callsProvider{results: []error{
		errors.New(`openai: status 503: {"error":{"message":"overloaded"}}`),
		errors.New(`openai: status 500: {"error":{"message":"internal"}}`),
	}}
	paced := pacedProvider{inner: fake, pace: p, key: testBudget,
		retry: paceRetryFromConfig(agent.RetryConfig{ConnectAttempts: 3, ConnectInterval: 10 * time.Millisecond})}

	if err := drain(t, paced.Stream(context.Background(), llm.CompletionRequest{})); err != nil {
		t.Fatalf("stream failed after retries: %v", err)
	}
	if fake.count() != 3 {
		t.Fatalf("attempt count = %d, want 3 (two failures then success)", fake.count())
	}

	// One replay then give up: two attempts, and the error is not swallowed.
	done := &callsProvider{results: []error{
		errors.New(`openai: status 502: bad gateway`),
		errors.New(`openai: status 502: bad gateway`),
	}}
	paced = pacedProvider{inner: done, pace: p, key: testBudget,
		retry: paceRetryFromConfig(agent.RetryConfig{ConnectAttempts: 1, ConnectInterval: 10 * time.Millisecond})}
	if _, _, _, err := paced.Complete(context.Background(), llm.CompletionRequest{}); err == nil {
		t.Fatal("Complete swallowed the failure")
	}
	if done.count() != 2 {
		t.Fatalf("Complete attempt count = %d, want 2 (non-streaming keeps its ladder)", done.count())
	}
}

// A refusal is learned before the replay, and the replay waits for the window
// instead of landing 500ms later inside it.
func TestWrapperWaitsForTheWindowBeforeReplayingARefusal(t *testing.T) {
	p := newTestPacer()
	fake := &callsProvider{results: []error{
		errors.New(perMinuteRefusal(60, time.Now().Add(150*time.Millisecond))),
	}}
	paced := pacedProvider{inner: fake, pace: p, key: testBudget, retry: paceRetry{attempts: 3}}

	start := time.Now()
	if err := drain(t, paced.Stream(context.Background(), llm.CompletionRequest{})); err != nil {
		t.Fatalf("stream failed: %v", err)
	}
	elapsed := time.Since(start)
	if fake.count() != 2 {
		t.Fatalf("attempt count = %d, want 2 (refusal then replay)", fake.count())
	}
	// 60/min = 1.05s spacing, and the replay must not be the library's 500ms.
	if elapsed < time.Second {
		t.Fatalf("replay started after %v, want it held for the window (~1.05s)", elapsed)
	}
}

// Once tokens reached the caller, a replay would duplicate output: the error goes
// up instead, exactly as before.
func TestWrapperDoesNotReplayAfterOutputIsCommitted(t *testing.T) {
	p := newTestPacer()
	fake := &callsProvider{
		results: []error{errors.New(`openai: status 502: bad gateway`)},
		events:  []llm.StreamEvent{{Type: llm.SETextDelta, Text: "partial"}},
		partial: []bool{true},
	}
	paced := pacedProvider{inner: fake, pace: p, key: testBudget, retry: paceRetry{attempts: 3}}
	if err := drain(t, paced.Stream(context.Background(), llm.CompletionRequest{})); err == nil {
		t.Fatal("committed stream error was swallowed")
	}
	if fake.count() != 1 {
		t.Fatalf("attempt count = %d, want 1 (no replay after output)", fake.count())
	}
}

// A quota refusal is not a cadence problem: the ladder must not replay it.
func TestWrapperDoesNotReplayAQuotaRefusal(t *testing.T) {
	p := newTestPacer()
	fake := &callsProvider{results: []error{errors.New(dailyRefusal())}}
	paced := pacedProvider{inner: fake, pace: p, key: testBudget, retry: paceRetry{attempts: 3}}
	if err := drain(t, paced.Stream(context.Background(), llm.CompletionRequest{})); err == nil {
		t.Fatal("daily refusal was swallowed")
	}
	if fake.count() != 1 {
		t.Fatalf("attempt count = %d, want 1 (quota belongs to failover)", fake.count())
	}
}

// A refusal names a window in its body. A window longer than any retry can wait
// out — the daily budget — is a hold, not a cadence: work must park until it
// reopens instead of spending it again every few seconds until midnight.
func TestRefusalHoldReadsOnlyWindowsNoRetryCanWaitOut(t *testing.T) {
	reset := time.Now().Add(9 * time.Hour).Truncate(time.Second)
	cases := []struct {
		name string
		msg  string
		hold bool
	}{
		{"daily budget", refusalText("openrouter_free_tier_daily", 1000, reset), true},
		{"per-minute budget", perMinuteRefusal(20, time.Now().Add(2*time.Second)), false},
		{"refusal naming no window", `openai: status 429: {"error":{"message":"too many requests"}}`, false},
		{"transport failure", `openai: status 502: bad gateway`, false},
		{"window already open", refusalText("openrouter_free_tier_daily", 1000, time.Now().Add(-time.Minute)), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			until, held := refusalHold(tc.msg)
			if held != tc.hold {
				t.Fatalf("held=%v want %v (until=%v)", held, tc.hold, until)
			}
			if !held {
				return
			}
			if until.Sub(reset).Abs() > time.Second {
				t.Fatalf("hold until %v, want the named reset %v", until, reset)
			}
			if !refusalParksWork(errors.New(tc.msg)) {
				t.Fatal("a held refusal must park the callers that only see the error")
			}
		})
	}
}

// The inner same-provider ladder (the one above the pacer, below failover) used to
// replay a daily refusal twice: three physical calls per attempt, spacing the
// churn at the pacer's 3.15s. It must now ask once and stop.
func TestSameProviderRetryDoesNotReplayADailyRefusal(t *testing.T) {
	defer withZeroRetryBackoff()()
	refusal := refusalText("openrouter_free_tier_daily", 1000, time.Now().Add(9*time.Hour))
	for _, mode := range usageModes {
		t.Run(mode.name, func(t *testing.T) {
			p := &scriptedLLMProvider{err: errors.New(refusal)}
			r := runLogicalCall(t.Context(), mode.stream, "daily-hold", singleProfileHooks(p, agent.RetryConfig{StreamAttempts: 2}))
			if r.err == nil {
				t.Fatal("daily refusal was swallowed")
			}
			if p.calls != 1 {
				t.Fatalf("calls=%d, want 1: a daily refusal must not be replayed", p.calls)
			}
		})
	}
}

// The per-minute refusal is the opposite case: the pacer scheduled the window, so
// the ladder must still replay after it.
func TestSameProviderRetryStillReplaysAPacedRefusal(t *testing.T) {
	defer withZeroRetryBackoff()()
	refusal := perMinuteRefusal(20, time.Now().Add(2*time.Second))
	for _, mode := range usageModes {
		t.Run(mode.name, func(t *testing.T) {
			p := &scriptedLLMProvider{err: errors.New(refusal)}
			r := runLogicalCall(t.Context(), mode.stream, "paced-replay", singleProfileHooks(p, agent.RetryConfig{StreamAttempts: 2}))
			if r.err == nil {
				t.Fatal("per-minute refusal was swallowed")
			}
			if p.calls != 3 {
				t.Fatalf("calls=%d, want 3 (first attempt plus two replays)", p.calls)
			}
		})
	}
}
