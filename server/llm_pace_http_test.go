package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/Autumn-27/norma/llm"

	"github.com/fxinfo24/ARTEX/agent"
)

// openRouterStub answers /chat/completions the way the live endpoint does: a
// normal completion, or the exact free-tier refusal body with the X-RateLimit-*
// headers OpenRouter documents, once the allowance for the current minute is
// spent. It counts every request it receives, which is how a hidden provider
// retry (one that burns budget before the caller ever sees the 429) shows up.
type openRouterStub struct {
	mu       sync.Mutex
	limit    int         // requests permitted per minute; 0 = unlimited
	refuseN  int         // refuse the first N requests whatever the allowance
	interim5 int         // answer 500 to the first N requests
	sent     []time.Time // arrival time of every request
	refusals []time.Time
}

func (o *openRouterStub) count() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return len(o.sent)
}

func (o *openRouterStub) refusalsCount() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return len(o.refusals)
}

// requestLog returns how far apart the arriving requests were.
func (o *openRouterStub) gaps() []time.Duration {
	o.mu.Lock()
	defer o.mu.Unlock()
	var out []time.Duration
	for i := 1; i < len(o.sent); i++ {
		out = append(out, o.sent[i].Sub(o.sent[i-1]))
	}
	return out
}

func (o *openRouterStub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	o.mu.Lock()
	now := time.Now()
	o.sent = append(o.sent, now)
	refuse := o.refuseN > 0
	if refuse {
		o.refuseN--
	}
	interim := o.interim5 > 0
	if interim {
		o.interim5--
	}
	spent := 0
	for _, at := range o.sent {
		if now.Sub(at) < time.Minute {
			spent++
		}
	}
	overLimit := o.limit > 0 && spent > o.limit
	if refuse || overLimit {
		o.refusals = append(o.refusals, now)
	}
	o.mu.Unlock()

	switch {
	case interim:
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		fmt.Fprint(w, `{"error":{"message":"internal"}}`)
	case refuse || overLimit:
		// The body published at https://openrouter.ai/blog/llm-api-rate-limits and
		// captured from this account's own logs on 2026-12-04.
		// The live endpoint resets at the top of the next minute; a short window
		// here keeps the test quick while exercising the same wait.
		reset := now.Add(300 * time.Millisecond)
		body := map[string]any{"error": map[string]any{
			"message": "Rate limit exceeded: free-models-per-min. ",
			"code":    429,
			"metadata": map[string]any{
				"headers": map[string]string{
					"X-RateLimit-Limit":     strconv.Itoa(o.limit),
					"X-RateLimit-Remaining": "0",
					"X-RateLimit-Reset":     strconv.FormatInt(reset.UnixMilli(), 10),
				},
				"limit_source": "openrouter_free_tier_per_minute",
				"remedy_hint":  "Slow down requests to free models, or retry after the per-minute window resets.",
			},
		}}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-RateLimit-Limit", strconv.Itoa(o.limit))
		w.Header().Set("X-RateLimit-Remaining", "0")
		w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(reset.UnixMilli(), 10))
		w.WriteHeader(http.StatusTooManyRequests)
		_ = json.NewEncoder(w).Encode(body)
	default:
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":"x","object":"chat.completion","model":"stub",`+
			`"choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],`+
			`"usage":{"prompt_tokens":3,"completion_tokens":1,"total_tokens":4}}`)
	}
}

// completionRequest is the smallest request the provider will send.
func completionRequest() llm.CompletionRequest {
	return llm.CompletionRequest{Messages: []llm.Message{llm.UserText("ping")}, MaxTokens: 8}
}

// pacedProviderFromConfig assembles a provider exactly as providerForProfile does
// for a profile: pacer seeding, library retries off, wrapper owns the ladder.
func pacedProviderFromConfig(t *testing.T, s *Server, model, baseURL string) (string, func(context.Context) error) {
	t.Helper()
	cfg := agent.ConfigFrom("openai", model, baseURL, "sk-or-v1-stub", "")
	key, retry := s.preparePace(&cfg)
	prepareInner(&cfg)
	prov, err := cfg.NewProvider()
	if err != nil {
		t.Fatalf("build provider: %v", err)
	}
	paced := s.paceProvider(prov, key, retry)
	return key, func(ctx context.Context) error {
		_, _, _, err := paced.Complete(ctx, completionRequest())
		return err
	}
}

// A :free model carries the documented 20/minute allowance, so the first call is
// already paced: the stub never has to refuse one.
func TestFreeTierModelIsPacedBeforeAnyRefusal(t *testing.T) {
	stub := &openRouterStub{limit: freeTierRequestsPer}
	srv := httptest.NewServer(stub)
	defer srv.Close()
	s := &Server{llmPace: newLLMPacer(nil, nil)}
	key, call := pacedProviderFromConfig(t, s, "nvidia/nemotron-3.5-lightning:free", srv.URL)

	if rpm := s.llmPace.knownLimit(key); rpm != freeTierRequestsPer {
		t.Fatalf("free model started at %v requests/minute, want the documented %d", rpm, freeTierRequestsPer)
	}
	ctx := context.Background()
	for i := range 3 {
		if err := call(ctx); err != nil {
			t.Fatalf("call %d failed: %v", i+1, err)
		}
	}
	if got := stub.refusalsCount(); got != 0 {
		t.Fatalf("a paced free-tier model was still refused %d times", got)
	}
	for i, gap := range stub.gaps() {
		if gap < 3*time.Second {
			t.Fatalf("gap %d between requests = %v, want ~3.15s", i, gap)
		}
	}
}

// A model with no documented allowance learns from a real refusal: the library is
// not allowed to replay it (the stub would see 4 requests for one call), the
// pacer waits out the window, and the replay then succeeds.
func TestRefusalIsLearnedOverRealHTTPWithoutHiddenReplays(t *testing.T) {
	stub := &openRouterStub{limit: 30, refuseN: 1}
	srv := httptest.NewServer(stub)
	defer srv.Close()
	s := &Server{llmPace: newLLMPacer(nil, nil)}
	key, call := pacedProviderFromConfig(t, s, "acme/paid-model", srv.URL)

	start := time.Now()
	if err := call(context.Background()); err != nil {
		t.Fatalf("call failed after the replay: %v", err)
	}
	if got := s.llmPace.knownLimit(key); got != 30 {
		t.Fatalf("learned %v requests/minute from the refusal, want 30", got)
	}
	// One refusal + one replay. The library's own ladder would have made this 4.
	if got := stub.count(); got != 2 {
		t.Fatalf("the stub saw %d requests for one paced call, want 2 (no hidden replay)", got)
	}
	if got := stub.refusalsCount(); got != 1 {
		t.Fatalf("refusals = %d, want 1", got)
	}
	if elapsed := time.Since(start); elapsed < 500*time.Millisecond {
		t.Fatalf("the replay came after %v; a fixed 500ms backoff would not clear the window", elapsed)
	}
}

// The wrapper's ladder replaces the library's, so a transient 5xx is still
// retried — and each retry is exactly one HTTP request.
func TestTransientFailureIsRetriedOncePerAttempt(t *testing.T) {
	stub := &openRouterStub{interim5: 2}
	srv := httptest.NewServer(stub)
	defer srv.Close()
	s := &Server{llmPace: newLLMPacer(nil, nil)}

	cfg := agent.ConfigFrom("openai", "acme/paid-model", srv.URL, "sk-or-v1-stub", "")
	cfg.Retry.ConnectAttempts, cfg.Retry.ConnectInterval = 3, 10*time.Millisecond
	key, retry := s.preparePace(&cfg)
	prepareInner(&cfg)
	prov, err := cfg.NewProvider()
	if err != nil {
		t.Fatal(err)
	}
	paced := s.paceProvider(prov, key, retry)
	if _, _, _, err := paced.Complete(context.Background(), completionRequest()); err != nil {
		t.Fatalf("call failed: %v", err)
	}
	if got := stub.count(); got != 3 {
		t.Fatalf("the stub saw %d requests, want 3 (two 500s, one success, no library retries)", got)
	}
}
