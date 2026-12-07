package server

import (
	"context"
	"errors"
	"iter"
	"testing"
	"time"

	"github.com/Autumn-27/norma/llm"

	"github.com/fxinfo24/ARTEX/agent"
	"github.com/fxinfo24/ARTEX/llmpool"
)

// The failover pool sits UNDER the same-provider retry ladder: applyLLM builds the
// pool (server.go, poolForActive/poolForBinding) and streamTaskLLM wraps whatever
// currentFor resolved in its retry loop. A profile that refuses therefore costs one
// attempt on the next profile, not a retry wait in front of the switch — the
// 20s/40s waits only run once the whole chain has failed.
//
// The tests below pin that composition from the outside: they hand streamTaskLLM a
// real *llmpool.Pool as its provider, exactly as currentFor can, and assert what
// happens to the head profile. Rebuilding the provider chain so each member carries
// its own retry ladder — the one refactor that would put minutes of waiting in front
// of a working model — breaks both of them.

// sharedPoolRefusal is the refusal this provider returned throughout task 27: an
// upstream shared-pool per-minute limit on a :free model. It is transient (so the
// pool fails over) and it names no window (so waiting cannot be assumed to help).
var poolOrderRefusal = errors.New(`openai: status 429: {"error":{"message":"Provider returned error","code":429,` +
	`"metadata":{"raw":"baidu/ernie-5.5-flash-preview:free is temporarily rate-limited upstream.",` +
	`"provider_error_code":"tpm_rate_limit_exceeded","limit_source":"upstream_provider_shared_pool"}}}`)

// silentRefuseProvider refuses every call before emitting an event: the safe window
// in which the pool is allowed to try the next profile.
type silentRefuseProvider struct {
	err   error
	calls int
}

func (p *silentRefuseProvider) Stream(context.Context, llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	p.calls++
	// An empty scripted result means the pool never sees an emitted event.
	return func(yield func(llm.StreamEvent, error) bool) {
		yield(llm.StreamEvent{}, p.err)
	}
}

func (p *silentRefuseProvider) Complete(context.Context, llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	p.calls++
	return llm.Message{}, "", llm.Usage{}, p.err
}

// scriptedOKProvider answers a stream with one text block.
type scriptedOKProvider struct {
	calls int
}

func (p *scriptedOKProvider) Stream(context.Context, llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	p.calls++
	return func(yield func(llm.StreamEvent, error) bool) {
		for _, ev := range []llm.StreamEvent{
			{Type: llm.SEMessageStart},
			{Type: llm.SETextDelta, Text: "done"},
			{Type: llm.SEMessageDelta, StopReason: "end_turn"},
			{Type: llm.SEMessageStop},
		} {
			if !yield(ev, nil) {
				return
			}
		}
	}
}

func (p *scriptedOKProvider) Complete(context.Context, llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	p.calls++
	return llm.Message{
		Role:    llm.RoleAssistant,
		Content: []llm.ContentBlock{llm.TextBlock("done")},
	}, "end_turn", llm.Usage{}, nil
}

// orderPool builds the two-profile chain the tests drive: a head that always
// refuses, and a healthy fallback, with ranks mirroring the real chain (the head
// outranks the configured priority so it is always tried first).
func orderPool(head, tail llm.Provider) *llmpool.Pool {
	return llmpool.New([]*llmpool.Member{
		{ID: 3, Name: "ernie-5.5-flash", Model: "baidu/ernie-5.5-flash-preview:free",
			Rank: llmpool.RankActive, WindowTokens: 200000, Prov: head},
		{ID: 1, Name: "OpenRouter", Model: "nvidia/nemotron-3-ultra-550b-a55b:free",
			Rank: 0, WindowTokens: 200000, Prov: tail},
	}, llmpool.NewRegistry(nil, nil))
}

// TestRefusalSwitchesProfileBeforeAnyRetryWait is the regression this test exists
// for: with the real production waits in force (20s, then 40s), a refusal from the
// head profile must still cost only ONE head attempt and finish immediately. If the
// retry ladder ever ends up between the pool and its members, the head is called
// three times and this test either reports the extra call or trips its 5s bound.
func TestRefusalSwitchesProfileBeforeAnyRetryWait(t *testing.T) {
	head := &silentRefuseProvider{err: poolOrderRefusal}
	tail := &scriptedOKProvider{}
	pool := orderPool(head, tail)
	if pool == nil {
		t.Fatal("orderPool returned nil")
	}

	start := time.Now()
	events, err := collectTaskLLMStream(streamTaskLLM(t.Context(), "7", llm.CompletionRequest{},
		singleProfileHooks(pool, agent.RetryConfig{})))
	elapsed := time.Since(start)

	if err != nil {
		t.Fatalf("stream failed: %v (the pool should have switched to the healthy profile)", err)
	}
	if len(events) == 0 {
		t.Fatal("no events reached the caller")
	}
	if head.calls != 1 {
		t.Fatalf("refusing head profile called %d times, want 1: a retry ladder ran in front of the failover",
			head.calls)
	}
	if tail.calls != 1 {
		t.Fatalf("healthy profile called %d times, want 1", tail.calls)
	}
	// The production waits are 20s and 40s; anything near them means a wait ran
	// before the switch, whatever the call counts say.
	if elapsed > 5*time.Second {
		t.Fatalf("call took %v, want an immediate switch: a retry wait ran before the pool moved to the next profile",
			elapsed)
	}
}

// TestRetryLadderRunsAfterTheWholeChain pins the same ordering from the other side:
// when every profile fails, one ladder attempt covers the WHOLE chain (head, tail)
// before any wait and before the next attempt. A per-member ladder would produce
// head, head, head, tail, ... instead — the shape that wastes three 20s/40s waits on
// a profile the chain already knows is refusing.
func TestRetryLadderRunsAfterTheWholeChain(t *testing.T) {
	defer withZeroRetryBackoff()() // keep the test fast; the sequence is what matters

	var order []string
	head := &silentRefuseProvider{err: poolOrderRefusal}
	tail := &recordingRefuseProvider{name: "tail", order: &order, err: errors.New("openai: status 429: no credit")}
	headRec := &recordingRefuseProvider{name: "head", order: &order, err: poolOrderRefusal, inner: head}
	pool := orderPool(headRec, tail)

	_, err := collectTaskLLMStream(streamTaskLLM(t.Context(), "7", llm.CompletionRequest{},
		singleProfileHooks(pool, agent.RetryConfig{})))
	if err == nil {
		t.Fatal("stream succeeded, want the chain-exhausted error")
	}

	// 1 attempt + 2 same-provider retries = 3 passes over the 2-profile chain.
	want := []string{"head", "tail", "head", "tail", "head", "tail"}
	if len(order) != len(want) {
		t.Fatalf("chain attempted %v (%d calls), want %v (%d calls)", order, len(order), want, len(want))
	}
	for i := range want {
		if order[i] != want[i] {
			t.Fatalf("chain attempted %v, want %v: the ladder retried one profile before trying the next",
				order, want)
		}
	}
}

// recordingRefuseProvider appends its name to a shared call order and then refuses.
type recordingRefuseProvider struct {
	name  string
	order *[]string
	err   error
	inner *silentRefuseProvider
	calls int
}

func (p *recordingRefuseProvider) Stream(context.Context, llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	p.calls++
	if p.inner != nil {
		p.inner.calls++
	}
	*p.order = append(*p.order, p.name)
	return func(yield func(llm.StreamEvent, error) bool) {
		yield(llm.StreamEvent{}, p.err)
	}
}

func (p *recordingRefuseProvider) Complete(context.Context, llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	p.calls++
	*p.order = append(*p.order, p.name)
	return llm.Message{}, "", llm.Usage{}, p.err
}
