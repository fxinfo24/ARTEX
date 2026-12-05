package server

// A provider publishes its request budget in two places: its documentation, and
// a 429 body (X-RateLimit-Limit / X-RateLimit-Reset plus limit_source). Nothing
// in the request path read either, so a task run burst at full speed and the
// retry loop replayed into the window it had just spent — "pre-commit stream
// failure, retrying on the same provider after 500ms" against a per-minute
// limit.
//
// llmPacer turns that into a schedule. Once a limit is known for a budget, the
// next request may start only interval after the previous one started, and a
// reset pushes the whole schedule past the window the provider named.
//
// The pacer owns retries as well. A provider library retry is invisible: it
// happens inside one Stream call, after the refusal, before the caller can
// learn anything, and each attempt spends the budget again. So the library is
// built with its own retries off (server.go) and pacedProvider replays here
// instead, where a refusal first teaches the pacer and the next attempt waits
// for the window rather than re-entering it.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"iter"
	"log"
	"math"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Autumn-27/norma/llm"

	"github.com/fxinfo24/ARTEX/agent"
)

// paceMargin widens the learned interval slightly so a schedule that is exactly
// on the limit does not trip it through rounding at the provider.
const paceMargin = 1.05

// paceResetSlack is added to a provider's reset moment: the window closes at the
// named instant, and a request that lands on the boundary competes with everyone
// else who waited for it.
const paceResetSlack = 250 * time.Millisecond

// Only a per-minute window can be paced: the gap between calls is a fraction of
// it. Longer windows (OpenRouter also refuses on a 1000/day budget) are quota,
// not cadence — waiting out a daily reset would park every task for hours, and
// spacing calls by that number would be nonsense, so they are left to failover.
const (
	paceShortestInterval = 250 * time.Millisecond
	paceLongestInterval  = 30 * time.Second
	paceLongestReset     = 2 * time.Minute
)

// OpenRouter documents one per-minute free-tier allowance for every account —
// "up to 20 requests per minute" on model IDs ending in :free, whatever credits
// the account has bought — and states that successful responses carry no
// X-RateLimit-* headers, so a limit cannot be read before the first refusal. The
// suffix is an exact marker rather than an inference, so pacing starts from the
// documented number and a refusal still overrides it. See
// https://openrouter.ai/docs/api_reference/limits.
const (
	freeTierModelSuffix = ":free"
	freeTierRequestsPer = 20
)

var (
	paceLimitHeader  = regexp.MustCompile(`(?i)"?x-ratelimit-limit"?\s*[:=]\s*"?(\d+(?:\.\d+)?)`)
	paceResetHeader  = regexp.MustCompile(`(?i)"?x-ratelimit-reset"?\s*[:=]\s*"?(\d{9,19})`)
	paceRetryAfter   = regexp.MustCompile(`(?i)\bretry[-_ ]after"?\s*[:=]\s*"?(\d+(?:\.\d+)?)`)
	pacePerMinuteTag = regexp.MustCompile(`(?i)per[-_ ]?min(?:ute)?\b|\brpm\b|free-models-per-min`)
	pacePerDayTag    = regexp.MustCompile(`(?i)per[-_ ]?day\b|\bdaily\b|\brpd\b`)
)

// paceState is one budget's schedule.
type paceState struct {
	rpm      float64       // requests/minute once known; 0 = not learned yet
	interval time.Duration // minimum spacing between request starts; 0 = not learned yet
	next     time.Time     // earliest start of the next request
	loaded   bool          // persistence already consulted for this budget
}

// llmPacer spaces requests per budget key. Zero value is unusable; use
// newLLMPacer.
type llmPacer struct {
	mu    sync.Mutex
	byKey map[string]*paceState
	// load/save persist what a refusal taught us, so a restart does not spend a
	// fresh refusal relearning a limit the provider already stated. nil = memory only.
	load func(key string) (float64, bool)
	save func(key string, rpm float64)
}

func newLLMPacer(load func(string) (float64, bool), save func(string, float64)) *llmPacer {
	return &llmPacer{byKey: map[string]*paceState{}, load: load, save: save}
}

// paceIdentity names the budget a request spends. A provider counts requests per
// credential, not per profile row: two profiles saved with the same key against
// the same endpoint draw on one allowance, so they must share one schedule or
// they pace past each other and both get refused. The key is hashed so it never
// reaches a log line or an error report.
func paceIdentity(baseURL, apiKey string) string {
	host := "default"
	if u, err := url.Parse(baseURL); err == nil && u.Host != "" {
		host = u.Host
	}
	sum := sha256.Sum256([]byte(apiKey))
	return host + "/" + hex.EncodeToString(sum[:4])
}

// seed records a limit the operator declared (a profile's rate_per_minute), the
// documented free-tier allowance, or one an earlier refusal persisted. It never
// overrides a cadence already in force. The source is logged once per budget so
// pacing being in force is visible before the first call.
func (p *llmPacer) seed(key string, rpm float64, source string) {
	if p == nil || rpm <= 0 {
		return
	}
	p.mu.Lock()
	st := p.stateLocked(key)
	if st.interval > 0 {
		p.mu.Unlock()
		return
	}
	st.rpm = rpm
	st.interval = clampInterval(time.Duration(math.Ceil(float64(time.Minute) / rpm * paceMargin)))
	interval := st.interval
	p.mu.Unlock()
	log.Printf("[llm-pace] %s: pacing at %s requests/minute (%s), spacing calls %v apart",
		key, formatCount(rpm), source, interval)
}

// knownLimit reports the cadence in force for a budget, consulting persistence
// once. 0 means nothing is known and calls are not paced.
func (p *llmPacer) knownLimit(key string) float64 {
	if p == nil {
		return 0
	}
	p.mu.Lock()
	st := p.stateLocked(key)
	if st.interval > 0 {
		rpm := st.rpm
		p.mu.Unlock()
		return rpm
	}
	load := p.load
	if st.loaded || load == nil {
		p.mu.Unlock()
		return 0
	}
	st.loaded = true
	p.mu.Unlock()
	rpm, ok := load(key)
	if !ok || rpm <= 0 {
		return 0
	}
	p.seed(key, rpm, "remembered from an earlier refusal")
	return rpm
}

// intervalFor reports the spacing in force for a budget (0 = unpaced).
func (p *llmPacer) intervalFor(key string) time.Duration {
	if p == nil {
		return 0
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if st := p.byKey[key]; st != nil {
		return st.interval
	}
	return 0
}

func clampInterval(d time.Duration) time.Duration {
	return min(max(d, paceShortestInterval), paceLongestInterval)
}

func (p *llmPacer) stateLocked(key string) *paceState {
	st := p.byKey[key]
	if st == nil {
		st = &paceState{}
		p.byKey[key] = st
	}
	return st
}

// wait blocks until this key may start a request, claiming the slot so that
// concurrent callers queue behind each other instead of all passing at once.
//
// The claim schedules from the instant the slot is handed out, which is early: it
// is the caller's own start that reaches the provider, and that can be later than
// the claim by however long the goroutine takes to get there. `started` reports
// the real instant and pushes the schedule back by the difference, so the spacing
// holds between calls that were sent, not between slots that were promised.
func (p *llmPacer) wait(ctx context.Context, key string) error {
	for {
		at, ok := p.claim(key, time.Now())
		if ok {
			return nil
		}
		t := time.NewTimer(time.Until(at))
		select {
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		case <-t.C:
			// Re-check: a caller that started late, or another caller that claimed
			// the slot while this one slept, may have pushed the schedule further out.
		}
	}
}

// claim is the scheduling decision on its own: at instant now, may this caller
// start? When it may, the slot is taken (this is the reservation) and the answer is
// (now, true). When it may not, the answer is the instant to come back at,
// (next, false). Keeping it free of timers lets the recorded timeline be replayed
// in a test without sleeping.
func (p *llmPacer) claim(key string, now time.Time) (at time.Time, ok bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	st := p.stateLocked(key)
	if st.next.After(now) {
		return st.next, false
	}
	if st.interval > 0 {
		st.next = now.Add(st.interval)
	}
	return now, true
}

// started records when a request actually left for the provider and moves the
// schedule to one interval after that instant. Without it the next call is spaced
// from the slot this one was promised, and a late wake-up (scheduling, GC, a slow
// request build) eats the difference out of the provider's window. Ignored when the
// budget is unpaced.
func (p *llmPacer) started(key string, at time.Time) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	st := p.byKey[key]
	if st == nil || st.interval <= 0 {
		return
	}
	if next := at.Add(st.interval); next.After(st.next) {
		st.next = next
	}
}

// observe reads a provider's limit out of a refusal and records it. Anything
// that is not a rate-limit refusal is ignored, so real failures keep their own
// path through the caller's retry and failover logic.
func (p *llmPacer) observe(key string, err error) {
	if err == nil {
		return
	}
	limit, reset, ok := paceFromMessage(err.Error())
	if !ok {
		return
	}
	p.mu.Lock()
	st := p.stateLocked(key)
	before, learned := st.interval, false
	if limit > 0 {
		st.rpm = limit
		st.interval = clampInterval(time.Duration(math.Ceil(float64(time.Minute) / limit * paceMargin)))
		learned = before != st.interval
	}
	// The refused request spent its slot, so the next one keeps the full spacing
	// even when the reset is nearer than one interval.
	if st.interval > 0 {
		if at := time.Now().Add(st.interval); at.After(st.next) {
			st.next = at
		}
	}
	// A reset hours away is a quota refill, not a window this pacer may sit on.
	if !reset.IsZero() && time.Until(reset) < paceLongestReset {
		if at := reset.Add(paceResetSlack); at.After(st.next) {
			st.next = at
		}
	}
	after := st.interval
	save := p.save
	p.mu.Unlock()
	if limit > 0 && learned {
		log.Printf("[llm-pace] %s: provider allows %s requests/minute; spacing calls %v apart", key, formatCount(limit), after)
		if save != nil {
			save(key, limit)
		}
	}
}

// paceFromMessage extracts the request budget a refusal names. OpenRouter puts
// both numbers in the 429 body (metadata.headers, limit_source) and, when
// present, in the HTTP headers quoted by the error text; either form is accepted.
// Only a per-minute refusal produces a cadence: the same shape carries the daily
// budget, whose reset is hours away and whose "limit" says nothing about how far
// apart two calls may be. Refusals that name no window, and plain 5xx, are left
// alone entirely.
// rateLimitRefusal reports whether a message is a provider refusing on request
// count (as opposed to a transport or server fault).
func rateLimitRefusal(msg string) bool {
	lower := strings.ToLower(msg)
	return strings.Contains(lower, "429") || strings.Contains(lower, "rate limit") ||
		strings.Contains(lower, "too many requests") || strings.Contains(lower, "free-models-per-")
}

func paceFromMessage(msg string) (limit float64, reset time.Time, ok bool) {
	if !rateLimitRefusal(msg) || (pacePerDayTag.MatchString(msg) && !pacePerMinuteTag.MatchString(msg)) {
		return 0, time.Time{}, false
	}
	if !pacePerMinuteTag.MatchString(msg) {
		return 0, time.Time{}, false
	}
	if m := paceLimitHeader.FindStringSubmatch(msg); m != nil {
		if n, err := strconv.ParseFloat(m[1], 64); err == nil && n > 0 {
			limit = n
		}
	}
	reset = paceResetFrom(msg)
	return limit, reset, limit > 0 || !reset.IsZero()
}

// paceResetFrom reads the moment a refusal's window reopens: X-RateLimit-Reset
// (an epoch in milliseconds or seconds) or Retry-After (seconds from now). Zero
// when the message names neither.
func paceResetFrom(msg string) time.Time {
	if m := paceResetHeader.FindStringSubmatch(msg); m != nil {
		if n, err := strconv.ParseInt(m[1], 10, 64); err == nil && n > 0 {
			// Milliseconds when it looks like an epoch in ms, seconds otherwise.
			if n > 1e12 {
				return time.UnixMilli(n)
			}
			return time.Unix(n, 0)
		}
		return time.Time{}
	}
	if m := paceRetryAfter.FindStringSubmatch(msg); m != nil {
		if n, err := strconv.ParseFloat(m[1], 64); err == nil && n > 0 {
			return time.Now().Add(time.Duration(n * float64(time.Second)))
		}
	}
	return time.Time{}
}

// refusalHold reports the instant a refusal lets work resume, for the refusals
// that are a closed window rather than a cadence: the daily budget, whose reset
// is hours away. A per-minute refusal is not one of these — the pacer already
// scheduled it — and neither is a 429 that names no reset (nothing to wait for).
//
// This is the fact the retry layers below need: replaying a daily refusal 500ms
// later, or once per cold block, spends a window that only reopens at the reset,
// so it must park the caller instead of asking again.
func refusalHold(msg string) (until time.Time, ok bool) {
	if !rateLimitRefusal(msg) {
		return time.Time{}, false
	}
	if _, _, paceable := paceFromMessage(msg); paceable {
		return time.Time{}, false // the pacer owns this one; it is minutes, not hours
	}
	reset := paceResetFrom(msg)
	if reset.IsZero() || time.Until(reset) <= paceLongestReset {
		return time.Time{}, false
	}
	return reset, true
}

// refusalResume is refusalHold for an error, so callers that only have the
// failure in hand (the compactor, the retry ladder) ask the same question.
func refusalResume(err error) (time.Time, bool) {
	if err == nil {
		return time.Time{}, false
	}
	return refusalHold(err.Error())
}

// refusalParksWork reports whether err is a refusal naming a window no retry can
// wait out. Every retry layer treats it as terminal: the only way to make
// progress is to stop until the window reopens.
func refusalParksWork(err error) bool {
	_, parked := refusalResume(err)
	return parked
}

func formatCount(n float64) string {
	if n == math.Trunc(n) {
		return strconv.FormatInt(int64(n), 10)
	}
	return strconv.FormatFloat(n, 'f', -1, 64)
}

// paceRetry is the replay ladder the pacer runs in place of the provider
// library's, so every attempt is visible here: a refusal is learned from before
// the next one starts, and a rate-limited attempt waits for the window instead
// of spending it again.
type paceRetry struct {
	attempts int // replays after the first attempt; 0 = no replay
	backoff  func(attempt int) time.Duration
}

// paceRetryFromConfig translates a profile's connect policy (0 = default 3,
// negative = off) into the ladder the wrapper runs. The default ladder matches
// the provider library's: 0.5s, 1s, 2s… capped at 8s.
func paceRetryFromConfig(r agent.RetryConfig) paceRetry {
	n := r.ConnectAttempts
	switch {
	case n < 0:
		n = 0
	case n == 0:
		n = 3
	}
	if r.ConnectInterval > 0 {
		fixed := r.ConnectInterval
		return paceRetry{attempts: n, backoff: func(int) time.Duration { return fixed }}
	}
	return paceRetry{attempts: n, backoff: func(attempt int) time.Duration {
		return min(500*time.Millisecond<<attempt, 8*time.Second)
	}}
}

// pacedProvider applies an llmPacer to one provider and owns its retries. It
// sits outside the usage recorder so the recorded latency stays the provider's,
// not ours.
type pacedProvider struct {
	inner llm.Provider
	pace  *llmPacer
	key   string
	retry paceRetry
}

// replayWorthwhile reports whether a failed attempt may be retried. A refusal the
// pacer scheduled a wait for is worth replaying after the window; a refusal it
// cannot wait out (an exhausted daily quota) is not — replaying it 500ms later
// spends the window again and fails the same way, so it belongs to failover.
func replayWorthwhile(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	if _, _, paceable := paceFromMessage(msg); paceable {
		return true
	}
	return !rateLimitRefusal(msg)
}

// pacedWait reports whether the pacer already scheduled a wait for err, so the
// retry must not add a blind backoff on top.
func pacedWait(err error) bool {
	if err == nil {
		return false
	}
	_, _, ok := paceFromMessage(err.Error())
	return ok
}

func (p pacedProvider) Stream(ctx context.Context, req llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	return func(yield func(llm.StreamEvent, error) bool) {
		for attempt := 0; ; attempt++ {
			if err := p.pace.wait(ctx, p.key); err != nil {
				yield(llm.StreamEvent{}, err)
				return
			}
			p.pace.started(p.key, time.Now())
			committed := false
			var attemptErr error
			var errEvent llm.StreamEvent
			for event, err := range p.inner.Stream(ctx, req) {
				if err != nil {
					attemptErr, errEvent = err, event // keep the event the provider carried
					break
				}
				if streamEventCommitsOutput(event) {
					committed = true // output reached the caller; replaying would duplicate it
				}
				if !yield(event, nil) {
					return
				}
			}
			if attemptErr == nil {
				return
			}
			p.pace.observe(p.key, attemptErr)
			if committed || ctx.Err() != nil || attempt >= p.retry.attempts ||
				!isRetryableStreamError(attemptErr) || !replayWorthwhile(attemptErr) {
				yield(errEvent, attemptErr)
				return
			}
			// A refusal already set the schedule; anything else backs off here.
			if !pacedWait(attemptErr) && sleepCtx(ctx, p.retry.backoff(attempt)) {
				yield(llm.StreamEvent{}, ctx.Err())
				return
			}
		}
	}
}

func (p pacedProvider) Complete(ctx context.Context, req llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	for attempt := 0; ; attempt++ {
		if err := p.pace.wait(ctx, p.key); err != nil {
			return llm.Message{}, "", llm.Usage{}, err
		}
		p.pace.started(p.key, time.Now())
		msg, raw, usage, err := p.inner.Complete(ctx, req)
		if err == nil {
			return msg, raw, usage, nil
		}
		p.pace.observe(p.key, err)
		if ctx.Err() != nil || attempt >= p.retry.attempts ||
			!isRetryableStreamError(err) || !replayWorthwhile(err) {
			return llm.Message{}, "", llm.Usage{}, err
		}
		if !pacedWait(err) && sleepCtx(ctx, p.retry.backoff(attempt)) {
			return llm.Message{}, "", llm.Usage{}, ctx.Err()
		}
	}
}

// paceProvider wraps prov with this server's pacer under a budget key. A nil
// pacer leaves the provider untouched.
func (s *Server) paceProvider(prov llm.Provider, key string, retry paceRetry) llm.Provider {
	if s.llmPace == nil || prov == nil {
		return prov
	}
	return pacedProvider{inner: prov, pace: s.llmPace, key: key, retry: retry}
}

// preparePace works out the budget cfg spends and what is already known about
// it, in this order:
//  1. a rate_per_minute the operator declared on the profile;
//  2. the documented free-tier allowance for a :free model (see above);
//  3. a cadence an earlier refusal persisted, so a restart starts paced.
//
// It also returns the retry ladder the wrapper should run, because the library's
// own retries are built off (see prepareInner).
func (s *Server) preparePace(cfg *agent.Config) (string, paceRetry) {
	key := paceIdentity(cfg.BaseURL, cfg.APIKey)
	retry := paceRetryFromConfig(cfg.Retry)
	if s.llmPace == nil {
		return key, retry
	}
	s.llmPace.seed(key, cfg.RatePerMinute, "declared by the profile")
	if strings.HasSuffix(cfg.Model, freeTierModelSuffix) {
		s.llmPace.seed(key, freeTierRequestsPer, "documented free-tier allowance for :free models")
	}
	s.llmPace.knownLimit(key)
	return key, retry
}

// prepareInner is the provider build that pairs with preparePace: the library
// must not run a retry ladder of its own, because a replay it makes is invisible
// to the pacer and lands inside the window the refusal just spent.
func prepareInner(cfg *agent.Config) {
	cfg.Retry.ConnectAttempts = -1
}

// paceKeySetting is the settings row remembering one budget's learned cadence.
func paceKeySetting(key string) string { return "llm.pace." + key }

// loadPacedLimit reads a cadence an earlier refusal persisted.
func (s *Server) loadPacedLimit(key string) (float64, bool) {
	if s.m == nil || s.m.pg == nil {
		return 0, false
	}
	raw, ok, err := s.m.pg.GetSetting(paceKeySetting(key))
	if err != nil || !ok {
		return 0, false
	}
	rpm, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
	if err != nil || rpm <= 0 {
		return 0, false
	}
	return rpm, true
}

// savePacedLimit remembers a learned cadence so the next process starts paced.
func (s *Server) savePacedLimit(key string, rpm float64) {
	if s.m == nil || s.m.pg == nil {
		return
	}
	if err := s.m.pg.SetSetting(paceKeySetting(key), formatCount(rpm)); err != nil {
		log.Printf("[llm-pace] remembering %s for %s failed: %v", formatCount(rpm), key, err)
	}
}
