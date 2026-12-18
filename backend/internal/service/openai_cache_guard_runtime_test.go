package service

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type openAICacheGuardTestCache struct {
	mu       sync.Mutex
	config   string
	sessions map[string]OpenAICacheGuardSessionSnapshot
	calls    int
}

func newOpenAICacheGuardTestCache(config string) *openAICacheGuardTestCache {
	return &openAICacheGuardTestCache{config: config, sessions: make(map[string]OpenAICacheGuardSessionSnapshot)}
}

func (c *openAICacheGuardTestCache) SetTempUnsched(context.Context, int64, *TempUnschedState) error {
	return nil
}

func (c *openAICacheGuardTestCache) GetTempUnsched(context.Context, int64) (*TempUnschedState, error) {
	return nil, nil
}

func (c *openAICacheGuardTestCache) DeleteTempUnsched(context.Context, int64) error { return nil }

func (c *openAICacheGuardTestCache) GetOpenAICacheGuardConfig(context.Context) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.config, nil
}

func (c *openAICacheGuardTestCache) RecordOpenAICacheGuardSessionRequest(
	_ context.Context,
	accountID int64,
	modelKey, sessionID string,
	promptTokens, cacheReadTokens int64,
	maxRequests, _ int,
) (OpenAICacheGuardSessionSnapshot, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls++
	key := openAICacheGuardFakeSessionKey(accountID, modelKey, sessionID)
	st := c.sessions[key]
	st.Count++
	if st.Count <= maxRequests {
		st.PromptTokens += promptTokens
		st.CacheReadTokens += cacheReadTokens
		c.sessions[key] = st
		return st, nil
	}
	c.sessions[key] = st
	return OpenAICacheGuardSessionSnapshot{Count: st.Count}, nil
}

func (c *openAICacheGuardTestCache) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.calls
}

func openAICacheGuardFakeSessionKey(accountID int64, model, sessionID string) string {
	return string(rune(accountID%127)) + "|" + model + "|" + sessionID
}

type openAICacheGuardRepoStub struct {
	AccountRepository
	mu   sync.Mutex
	stop []int64
	err  error
}

func (s *openAICacheGuardRepoStub) SetSchedulable(_ context.Context, id int64, schedulable bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return s.err
	}
	if !schedulable {
		s.stop = append(s.stop, id)
	}
	return nil
}

func (s *openAICacheGuardRepoStub) snapshot() []int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]int64(nil), s.stop...)
}

func resetOpenAICacheGuardForTest() {
	rt := openAICacheGuard
	rt.cfgMu.Lock()
	rt.cfgValid = false
	rt.cfgMu.Unlock()
	rt.cache = atomic.Value{}
}

func newOpenAICacheGuardTestRuntime(t *testing.T, config string) (*openAICacheGuardTestCache, *openAICacheGuardRepoStub, *RateLimitService) {
	t.Helper()
	resetOpenAICacheGuardForTest()
	cache := newOpenAICacheGuardTestCache(config)
	repo := &openAICacheGuardRepoStub{}
	rl := &RateLimitService{accountRepo: repo, tempUnschedCache: cache}
	return cache, repo, rl
}

type openAICacheGuardEventOpts struct {
	model   string
	session string
	ua      string
	groups  []int64
	prompt  int64
	cache   int64
	account int64
}

func feedOpenAICacheGuard(rl *RateLimitService, opts openAICacheGuardEventOpts) {
	if opts.model == "" {
		opts.model = "gpt-6.2-sol"
	}
	if opts.session == "" {
		opts.session = "session-1"
	}
	if opts.ua == "" {
		opts.ua = "Codex Desktop/0.178.0-alpha.5"
	}
	if opts.groups == nil {
		opts.groups = []int64{5}
	}
	if opts.account == 0 {
		opts.account = 1044
	}
	if opts.prompt == 0 {
		opts.prompt = 10_000
	}
	openAICacheGuard.process(openAICacheGuardEvent{
		accountID:       opts.account,
		model:           opts.model,
		sessionID:       opts.session,
		userAgent:       opts.ua,
		groupIDs:        opts.groups,
		promptTokens:    opts.prompt,
		cacheReadTokens: opts.cache,
		rl:              rl,
	})
}

func TestOpenAICacheGuardRuntime_DisabledByDefault(t *testing.T) {
	cache, repo, rl := newOpenAICacheGuardTestRuntime(t, "")
	for i := 0; i < 10; i++ {
		feedOpenAICacheGuard(rl, openAICacheGuardEventOpts{cache: 1000})
	}
	require.Empty(t, repo.snapshot())
	require.Zero(t, cache.count(), "disabled guard must not write Redis session state")
}

func TestOpenAICacheGuardRuntime_StopsAtTenthLowCacheRequest(t *testing.T) {
	cache, repo, rl := newOpenAICacheGuardTestRuntime(t, `{"enabled":true,"dry_run":false}`)

	for i := 0; i < 9; i++ {
		feedOpenAICacheGuard(rl, openAICacheGuardEventOpts{prompt: 10_000, cache: 7_900})
	}
	require.Empty(t, repo.snapshot(), "9 requests must not stop")

	feedOpenAICacheGuard(rl, openAICacheGuardEventOpts{prompt: 10_000, cache: 7_900})
	require.Equal(t, []int64{1044}, repo.snapshot(), "the 10th request at 79% must stop the account")
	require.Equal(t, 10, cache.count())

	// 11th request is past the evaluation point and must not write again.
	feedOpenAICacheGuard(rl, openAICacheGuardEventOpts{prompt: 10_000, cache: 0})
	require.Equal(t, []int64{1044}, repo.snapshot())
}

func TestOpenAICacheGuardRuntime_ExactlyThresholdDoesNotStop(t *testing.T) {
	_, repo, rl := newOpenAICacheGuardTestRuntime(t, `{"enabled":true,"dry_run":false}`)
	for i := 0; i < 10; i++ {
		feedOpenAICacheGuard(rl, openAICacheGuardEventOpts{prompt: 10_000, cache: 8_000})
	}
	require.Empty(t, repo.snapshot(), "exactly 80% meets the threshold and must not stop")
}

func TestOpenAICacheGuardRuntime_GroupScopeAndModelScope(t *testing.T) {
	cache, repo, rl := newOpenAICacheGuardTestRuntime(t, `{"enabled":true,"dry_run":false,"group_ids":[5]}`)

	for i := 0; i < 10; i++ {
		feedOpenAICacheGuard(rl, openAICacheGuardEventOpts{groups: []int64{12}, cache: 0})
	}
	require.Zero(t, cache.count(), "account only in group 12 is out of scope")
	require.Empty(t, repo.snapshot())

	for i := 0; i < 10; i++ {
		feedOpenAICacheGuard(rl, openAICacheGuardEventOpts{model: "gpt-image-2.5-flare", cache: 0})
	}
	require.Zero(t, cache.count(), "image models are out of scope")

	for i := 0; i < 10; i++ {
		feedOpenAICacheGuard(rl, openAICacheGuardEventOpts{groups: []int64{5}, cache: 1_000})
	}
	require.Equal(t, []int64{1044}, repo.snapshot())
}

func TestOpenAICacheGuardRuntime_ZeroCacheIsNormalForAllUserAgents(t *testing.T) {
	cache, repo, rl := newOpenAICacheGuardTestRuntime(t, `{"enabled":true,"dry_run":false}`)

	// Completely zero-cache requests are normal for any UA (custom UA included): count them,
	// but don't stop. This is not a UA allowlist.
	for i := 0; i < 20; i++ {
		feedOpenAICacheGuard(rl, openAICacheGuardEventOpts{ua: "CustomClient/9.9 (my-agent)", session: "s-custom-zero", cache: 0})
	}
	require.Empty(t, repo.snapshot())
	require.Equal(t, 20, cache.count(), "zero-cache requests are still counted, just not stopping")

	// AsyncOpenAI/Python gets the same universal rule.
	for i := 0; i < 20; i++ {
		feedOpenAICacheGuard(rl, openAICacheGuardEventOpts{ua: "AsyncOpenAI/Python 2.48.0", session: "s-async-zero", cache: 0})
	}
	require.Empty(t, repo.snapshot())

	// Once any cache exists but the 10-request cumulative rate is far below 80%, stop applies
	// to any UA too.
	for i := 0; i < 10; i++ {
		feedOpenAICacheGuard(rl, openAICacheGuardEventOpts{ua: "CustomClient/9.9 (my-agent)", session: "s-custom-low", cache: 1_000})
	}
	require.Equal(t, []int64{1044}, repo.snapshot())
}

func TestOpenAICacheGuardRuntime_NoSessionIsIgnored(t *testing.T) {
	cache, repo, rl := newOpenAICacheGuardTestRuntime(t, `{"enabled":true,"dry_run":false}`)
	for i := 0; i < 20; i++ {
		openAICacheGuard.process(openAICacheGuardEvent{
			accountID: 1044, model: "gpt-6.2-sol", userAgent: "Codex Desktop/0.178.0-alpha.5",
			groupIDs: []int64{5}, promptTokens: 10_000, rl: rl,
		})
	}
	require.Zero(t, cache.count())
	require.Empty(t, repo.snapshot())
}

func TestOpenAICacheGuardRuntime_DryRunDoesNotStop(t *testing.T) {
	cache, repo, rl := newOpenAICacheGuardTestRuntime(t, `{"enabled":true,"dry_run":true}`)
	for i := 0; i < 10; i++ {
		feedOpenAICacheGuard(rl, openAICacheGuardEventOpts{cache: 1_000})
	}
	require.Equal(t, 10, cache.count())
	require.Empty(t, repo.snapshot())
}

func TestOpenAICacheGuardRuntime_MinPromptTokensAndWriteFailure(t *testing.T) {
	t.Run("small prompts do not create session state", func(t *testing.T) {
		cache, repo, rl := newOpenAICacheGuardTestRuntime(t, `{"enabled":true,"dry_run":false,"min_prompt_tokens":2000}`)
		for i := 0; i < 10; i++ {
			feedOpenAICacheGuard(rl, openAICacheGuardEventOpts{prompt: 1_000, cache: 0})
		}
		require.Zero(t, cache.count())
		require.Empty(t, repo.snapshot())
	})

	t.Run("db failure does not panic and is not retried", func(t *testing.T) {
		cache, repo, rl := newOpenAICacheGuardTestRuntime(t, `{"enabled":true,"dry_run":false}`)
		repo.err = errors.New("db down")
		for i := 0; i < 10; i++ {
			feedOpenAICacheGuard(rl, openAICacheGuardEventOpts{cache: 0})
		}
		require.Equal(t, 10, cache.count())
		require.Empty(t, repo.snapshot())
	})
}

func TestObserveOpenAICacheGuardUsageHook(t *testing.T) {
	cache, repo, rl := newOpenAICacheGuardTestRuntime(t, `{"enabled":true,"dry_run":false}`)
	svc := &OpenAIGatewayService{rateLimitService: rl}
	account := &Account{ID: 1044, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, GroupIDs: []int64{5}, Schedulable: true}
	input := &OpenAIRecordUsageInput{
		Account:   account,
		Result:    &OpenAIForwardResult{Model: "gpt-6.2-sol", Usage: OpenAIUsage{InputTokens: 10_000, CacheReadInputTokens: 7_900}},
		SessionID: "hook-session",
		UserAgent: "Codex Desktop/0.178.0-alpha.5",
	}

	for i := 0; i < 10; i++ {
		svc.observeOpenAICacheGuardUsage(input)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if len(repo.snapshot()) == 1 && cache.count() == 10 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	require.Equal(t, 10, cache.count(), "hook must count all 10 requests")
	require.Equal(t, []int64{1044}, repo.snapshot(), "hook must feed the worker's stop path")
}
