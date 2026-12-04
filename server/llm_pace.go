package server

// A provider only publishes its request budget after it has refused a request:
// a 429 body carries X-RateLimit-Limit / X-RateLimit-Reset (OpenRouter's free
// tier reports "20 requests/minute" that way). Nothing in the request path read
// those numbers, so every caller kept bursting at full speed and the retry loop
// replayed into the window it had just spent — "pre-commit stream failure,
// retrying on the same provider after 500ms" against a per-minute limit.
//
// llmPacer turns that refusal into a schedule. Once a limit is known for a
// profile, the next request may start only interval after the previous one
// started, and a reset pushes the whole schedule past the window the provider
// named. Until a limit is learned nothing waits: pacing is not guessed from the
// model name, it comes from the provider's own answer.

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

// seed records a limit the operator declared (a profile's rate_per_minute) or an
// earlier refusal taught us. It never overrides a cadence already in force.
func (p *llmPacer) seed(key string, rpm float64) {
	if p == nil || rpm <= 0 {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	st := p.stateLocked(key)
	if st.interval > 0 {
		return
	}
	st.rpm = rpm
	st.interval = clampInterval(time.Duration(math.Ceil(float64(time.Minute) / rpm * paceMargin)))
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
	p.seed(key, rpm)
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

// wait blocks until this key may start a request, reserving the slot so that
// concurrent callers queue behind each other instead of all passing at once.
func (p *llmPacer) wait(ctx context.Context, key string) error {
	p.mu.Lock()
	st := p.stateLocked(key)
	at := time.Now()
	if st.next.After(at) {
		at = st.next
	}
	st.next = at
	if st.interval > 0 {
		st.next = at.Add(st.interval)
	}
	p.mu.Unlock()
	d := time.Until(at)
	if d <= 0 {
		return nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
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
func paceFromMessage(msg string) (limit float64, reset time.Time, ok bool) {
	lower := strings.ToLower(msg)
	rateLimited := strings.Contains(lower, "429") || strings.Contains(lower, "rate limit") ||
		strings.Contains(lower, "too many requests") || strings.Contains(lower, "free-models-per-")
	if !rateLimited || (pacePerDayTag.MatchString(msg) && !pacePerMinuteTag.MatchString(msg)) {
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
	if m := paceResetHeader.FindStringSubmatch(msg); m != nil {
		if n, err := strconv.ParseInt(m[1], 10, 64); err == nil && n > 0 {
			// Milliseconds when it looks like an epoch in ms, seconds otherwise.
			if n > 1e12 {
				reset = time.UnixMilli(n)
			} else {
				reset = time.Unix(n, 0)
			}
		}
	} else if m := paceRetryAfter.FindStringSubmatch(msg); m != nil {
		if n, err := strconv.ParseFloat(m[1], 64); err == nil && n > 0 {
			reset = time.Now().Add(time.Duration(n * float64(time.Second)))
		}
	}
	return limit, reset, limit > 0 || !reset.IsZero()
}

func formatCount(n float64) string {
	if n == math.Trunc(n) {
		return strconv.FormatInt(int64(n), 10)
	}
	return strconv.FormatFloat(n, 'f', -1, 64)
}

// pacedProvider applies an llmPacer to one provider. It sits outside the usage
// recorder so the recorded latency stays the provider's, not ours.
type pacedProvider struct {
	inner llm.Provider
	pace  *llmPacer
	key   string
}

func (p pacedProvider) Stream(ctx context.Context, req llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	return func(yield func(llm.StreamEvent, error) bool) {
		if err := p.pace.wait(ctx, p.key); err != nil {
			yield(llm.StreamEvent{}, err)
			return
		}
		for event, err := range p.inner.Stream(ctx, req) {
			if err != nil {
				p.pace.observe(p.key, err)
			}
			if !yield(event, err) {
				return
			}
		}
	}
}

func (p pacedProvider) Complete(ctx context.Context, req llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	if err := p.pace.wait(ctx, p.key); err != nil {
		return llm.Message{}, "", llm.Usage{}, err
	}
	msg, raw, usage, err := p.inner.Complete(ctx, req)
	p.pace.observe(p.key, err)
	return msg, raw, usage, err
}

// paceProvider wraps prov with this server's pacer under a budget key. A nil
// pacer leaves the provider untouched.
func (s *Server) paceProvider(prov llm.Provider, key string) llm.Provider {
	if s.llmPace == nil || prov == nil {
		return prov
	}
	return pacedProvider{inner: prov, pace: s.llmPace, key: key}
}

// preparePace returns the budget key for cfg and aligns the profile's retry
// policy with what is already known about that budget:
//   - a rate_per_minute the operator declared seeds the schedule before any call;
//   - a cadence an earlier refusal persisted seeds it after a restart;
//   - once a cadence is in force, the provider library's pre-stream retries are
//     turned off. Replaying a refused request 500ms later lands in the same
//     per-minute window, so each retry spends more of the budget that is already
//     gone; the pacer waits for the reset and the server's own same-provider
//     retry owns the replay instead.
func (s *Server) preparePace(cfg *agent.Config) string {
	key := paceIdentity(cfg.BaseURL, cfg.APIKey)
	if s.llmPace == nil {
		return key
	}
	s.llmPace.seed(key, cfg.RatePerMinute)
	rpm := s.llmPace.knownLimit(key)
	if rpm > 0 {
		cfg.Retry.ConnectAttempts = -1
		log.Printf("[llm-pace] %s: pacing at %s requests/minute, provider retries off (a replayed 429 spends the same window)",
			key, formatCount(rpm))
	}
	return key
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
