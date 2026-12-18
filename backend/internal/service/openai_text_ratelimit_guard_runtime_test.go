package service

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// ---------------------------------------------------------------------------
// 内存版缓存（实现 OpenAITextRateLimitGuardCache），用于驱动真实的 process/trip 逻辑。
// Redis 语义由 repository 层的 miniredis 测试覆盖。
// ---------------------------------------------------------------------------

type openAITextGuardFakeCache struct {
	mu         sync.Mutex
	config     string
	samples    map[string][]OpenAITextGuardSample
	state      map[string]OpenAITextGuardState
	tripped    map[string]bool
	cooled     map[string]map[int64]int64
	acctModels map[int64]map[string]bool
}

func newOpenAITextGuardFakeCache() *openAITextGuardFakeCache {
	return &openAITextGuardFakeCache{
		samples:    make(map[string][]OpenAITextGuardSample),
		state:      make(map[string]OpenAITextGuardState),
		tripped:    make(map[string]bool),
		cooled:     make(map[string]map[int64]int64),
		acctModels: make(map[int64]map[string]bool),
	}
}

func openAITextGuardFakeKey(accountID int64, model string) string {
	return string(rune(accountID%128)) + "|" + model
}

// TempUnschedCache 接口的三个方法在守卫路径上不会被调用，仅为满足字段类型。
func (c *openAITextGuardFakeCache) SetTempUnsched(context.Context, int64, *TempUnschedState) error {
	return nil
}

func (c *openAITextGuardFakeCache) GetTempUnsched(context.Context, int64) (*TempUnschedState, error) {
	return nil, nil
}

func (c *openAITextGuardFakeCache) DeleteTempUnsched(context.Context, int64) error { return nil }

func (c *openAITextGuardFakeCache) GetOpenAITextGuardConfig(context.Context) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.config, nil
}

func (c *openAITextGuardFakeCache) RecordOpenAITextGuardSample(_ context.Context, accountID int64, modelKey string, sample OpenAITextGuardSample, lookbackSeconds, maxSamples, _ int) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	key := openAITextGuardFakeKey(accountID, modelKey)
	samples := append(c.samples[key], sample)
	since := sample.EventMs - int64(lookbackSeconds)*1000
	kept := samples[:0]
	for _, s := range samples {
		if s.EventMs >= since {
			kept = append(kept, s)
		}
	}
	if len(kept) > maxSamples {
		kept = kept[len(kept)-maxSamples:]
	}
	c.samples[key] = append([]OpenAITextGuardSample(nil), kept...)
	return nil
}

func (c *openAITextGuardFakeCache) ListOpenAITextGuardSamples(_ context.Context, accountID int64, modelKey string, sinceMs int64, limit int) ([]OpenAITextGuardSample, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]OpenAITextGuardSample, 0)
	for _, s := range c.samples[openAITextGuardFakeKey(accountID, modelKey)] {
		if s.EventMs >= sinceMs {
			out = append(out, s)
		}
	}
	if limit > 0 && len(out) > limit {
		out = out[len(out)-limit:]
	}
	return out, nil
}

func (c *openAITextGuardFakeCache) GetOpenAITextGuardState(_ context.Context, accountID int64, modelKey string) (OpenAITextGuardState, bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	state, ok := c.state[openAITextGuardFakeKey(accountID, modelKey)]
	return state, ok, nil
}

func (c *openAITextGuardFakeCache) SetOpenAITextGuardState(_ context.Context, accountID int64, modelKey string, state OpenAITextGuardState, _ int) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.state[openAITextGuardFakeKey(accountID, modelKey)] = state
	return nil
}

func (c *openAITextGuardFakeCache) TrySetOpenAITextGuardTripped(_ context.Context, accountID int64, modelKey string, _ int64, _ int) (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	key := openAITextGuardFakeKey(accountID, modelKey)
	if c.tripped[key] {
		return false, nil
	}
	c.tripped[key] = true
	return true, nil
}

func (c *openAITextGuardFakeCache) DeleteOpenAITextGuardTripped(_ context.Context, accountID int64, modelKey string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.tripped, openAITextGuardFakeKey(accountID, modelKey))
	return nil
}

func (c *openAITextGuardFakeCache) ReserveOpenAITextGuardCooledSlot(_ context.Context, modelKey string, accountID int64, untilMs, nowMs int64, maxSlots int) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cooled[modelKey] == nil {
		c.cooled[modelKey] = make(map[int64]int64)
	}
	for id, until := range c.cooled[modelKey] {
		if until <= nowMs {
			delete(c.cooled[modelKey], id)
		}
	}
	if _, ok := c.cooled[modelKey][accountID]; ok {
		c.cooled[modelKey][accountID] = untilMs
		return 2, nil
	}
	if len(c.cooled[modelKey]) >= maxSlots {
		return 0, nil
	}
	c.cooled[modelKey][accountID] = untilMs
	return 1, nil
}

func (c *openAITextGuardFakeCache) ReleaseOpenAITextGuardCooledSlot(_ context.Context, modelKey string, accountID int64) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.cooled[modelKey], accountID)
	return nil
}

func (c *openAITextGuardFakeCache) RegisterOpenAITextGuardAccountModel(_ context.Context, accountID int64, modelKey string, _ int) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.acctModels[accountID] == nil {
		c.acctModels[accountID] = make(map[string]bool)
	}
	c.acctModels[accountID][modelKey] = true
	return nil
}

func (c *openAITextGuardFakeCache) ListOpenAITextGuardAccountModels(_ context.Context, accountID int64) ([]string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]string, 0, len(c.acctModels[accountID]))
	for model := range c.acctModels[accountID] {
		out = append(out, model)
	}
	return out, nil
}

func (c *openAITextGuardFakeCache) ClearOpenAITextGuardAccount(_ context.Context, accountID int64, modelTokens []string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, model := range modelTokens {
		key := openAITextGuardFakeKey(accountID, model)
		delete(c.samples, key)
		delete(c.state, key)
		delete(c.tripped, key)
		delete(c.cooled[model], accountID)
	}
	delete(c.acctModels, accountID)
	return nil
}

func (c *openAITextGuardFakeCache) sampleCount(accountID int64, model string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.samples[openAITextGuardFakeKey(accountID, model)])
}

// ---------------------------------------------------------------------------
// 账号仓储 stub：实现可选的原子 only-extend 写接口。
// ---------------------------------------------------------------------------

type openAITextGuardRepoWrite struct {
	id     int64
	scope  string
	until  time.Time
	reason string
}

type openAITextGuardRepoStub struct {
	AccountRepository
	mu                sync.Mutex
	writes            []openAITextGuardRepoWrite
	writeErr          error
	availableAccounts int
}

func (s *openAITextGuardRepoStub) SetModelRateLimitIfLater(_ context.Context, id int64, scope string, resetAt time.Time, reason string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.writeErr != nil {
		return false, s.writeErr
	}
	s.writes = append(s.writes, openAITextGuardRepoWrite{id: id, scope: scope, until: resetAt, reason: reason})
	return true, nil
}

func (s *openAITextGuardRepoStub) snapshot() []openAITextGuardRepoWrite {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]openAITextGuardRepoWrite(nil), s.writes...)
}

// CountOpenAITextGuardSchedulableAccounts makes the stub implement the optional
// minimum-available-accounts counter. Default 100 lets old tests pass; a test can
// set availableAccounts to exercise the floor.
func (s *openAITextGuardRepoStub) CountOpenAITextGuardSchedulableAccounts(_ context.Context, _ string) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.availableAccounts > 0 {
		return s.availableAccounts, nil
	}
	return 100, nil
}

// openAITextGuardLegacyRepoStub 只实现接口里的 SetModelRateLimit（无原子写），
// 用于验证降级路径。
type openAITextGuardLegacyRepoStub struct {
	AccountRepository
	mu     sync.Mutex
	writes []openAITextGuardRepoWrite
}

func (s *openAITextGuardLegacyRepoStub) SetModelRateLimit(_ context.Context, id int64, scope string, resetAt time.Time, reason ...string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	value := ""
	if len(reason) > 0 {
		value = reason[0]
	}
	s.writes = append(s.writes, openAITextGuardRepoWrite{id: id, scope: scope, until: resetAt, reason: value})
	return nil
}

func resetOpenAITextGuardForTest() {
	rt := openAITextGuard
	rt.cfgMu.Lock()
	rt.cfgValid = false
	rt.cfgMu.Unlock()
	rt.cache = atomic.Value{}
}

func newOpenAITextGuardTestRuntime(t *testing.T, config string) (*openAITextGuardFakeCache, *openAITextGuardRepoStub, *RateLimitService) {
	t.Helper()
	resetOpenAITextGuardForTest()
	cache := newOpenAITextGuardFakeCache()
	cache.config = config
	repo := &openAITextGuardRepoStub{}
	rl := &RateLimitService{accountRepo: repo, tempUnschedCache: cache}
	return cache, repo, rl
}

func openAITextGuardFeed(rl *RateLimitService, accountID int64, model string, ttftMs int) {
	// 让每条样本至少前进 2ms，模拟真实请求间隔（也避免同毫秒内事件排序歧义）。
	time.Sleep(2 * time.Millisecond)
	openAITextGuard.process(openAITextGuardEvent{
		accountID: accountID,
		model:     model,
		eventMs:   time.Now().UnixMilli(),
		ttftMs:    ttftMs,
		rl:        rl,
	})
}

const openAITextGuardTestModel = "gpt-6.3-astra"

func TestOpenAITextGuardRuntime_DisabledByDefault(t *testing.T) {
	cache, repo, rl := newOpenAITextGuardTestRuntime(t, "")

	for i := 0; i < 3; i++ {
		openAITextGuardFeed(rl, 1102, openAITextGuardTestModel, 31_000)
	}

	require.Empty(t, repo.snapshot())
	require.Zero(t, cache.sampleCount(1102, openAITextGuardTestModel), "disabled guard must not write Redis state")
}

func TestOpenAITextGuardRuntime_TripsAndWritesModelRateLimit(t *testing.T) {
	cache, repo, rl := newOpenAITextGuardTestRuntime(t, `{"enabled":true,"dry_run":false,"account_allowlist":[1102]}`)

	openAITextGuardFeed(rl, 1045, openAITextGuardTestModel, 60_000) // not allowlisted
	require.NotZero(t, cache.sampleCount(1045, openAITextGuardTestModel), "allowlist gates evaluation, not sampling")
	require.Empty(t, cache.state[openAITextGuardFakeKey(1045, openAITextGuardTestModel)], "non-allowlisted accounts are never evaluated")

	// 20 秒的样本已不再计入（旧 20s 规则已废）。
	for i := 0; i < 20; i++ {
		openAITextGuardFeed(rl, 1102, openAITextGuardTestModel, 21_000)
	}
	require.Empty(t, repo.snapshot(), "20s samples must not trip the 30s-only v3 rule")

	// 第 8 条 ≥30s 样本触发 30s 规则（默认 10 分钟窗口 × 8 次）。
	for i := 0; i < 8; i++ {
		openAITextGuardFeed(rl, 1102, openAITextGuardTestModel, 31_000)
	}

	writes := repo.snapshot()
	require.Len(t, writes, 1)
	require.Equal(t, int64(1102), writes[0].id)
	require.Equal(t, openAITextGuardTestModel, writes[0].scope)
	require.Equal(t, openAITextRateLimitGuardReason, writes[0].reason)
	require.WithinDuration(t, time.Now().Add(5*time.Minute), writes[0].until, time.Minute)

	cache.mu.Lock()
	state := cache.state[openAITextGuardFakeKey(1102, openAITextGuardTestModel)]
	tripped := cache.tripped[openAITextGuardFakeKey(1102, openAITextGuardTestModel)]
	cooled := len(cache.cooled[openAITextGuardTestModel])
	cache.mu.Unlock()
	require.Equal(t, 1, state.Trips)
	require.Equal(t, openAITextGuardModeLive, state.GuardMode)
	require.True(t, state.CooldownUntilMs > time.Now().UnixMilli())
	require.True(t, tripped)
	require.Equal(t, 1, cooled)

	// 冷却期内继续到达的慢样本不会再次写库。
	for i := 0; i < 6; i++ {
		openAITextGuardFeed(rl, 1102, openAITextGuardTestModel, 60_000)
	}
	require.Len(t, repo.snapshot(), 1)
}

func TestOpenAITextGuardRuntime_20sSamplesNoLongerTrip(t *testing.T) {
	_, repo, rl := newOpenAITextGuardTestRuntime(t, `{"enabled":true,"dry_run":false}`)

	for i := 0; i < 20; i++ {
		openAITextGuardFeed(rl, 1102, openAITextGuardTestModel, 21_000)
	}
	require.Empty(t, repo.snapshot(), "20s samples no longer count after removing the 20s rule")

	for i := 0; i < 7; i++ {
		openAITextGuardFeed(rl, 1102, openAITextGuardTestModel, 30_000)
	}
	require.Empty(t, repo.snapshot(), "7 x >=30s do not trip the 8-count rule")
	openAITextGuardFeed(rl, 1102, openAITextGuardTestModel, 30_000)
	require.Len(t, repo.snapshot(), 1, "8 x >=30s should trip")
}

func TestOpenAITextGuardRuntime_DryRunNeverWrites(t *testing.T) {
	cache, repo, rl := newOpenAITextGuardTestRuntime(t, `{"enabled":true,"dry_run":true}`)

	for i := 0; i < 8; i++ {
		openAITextGuardFeed(rl, 1102, openAITextGuardTestModel, 31_000)
	}

	require.Empty(t, repo.snapshot())
	require.NotZero(t, cache.sampleCount(1102, openAITextGuardTestModel), "dry-run still records samples for observation")
	cache.mu.Lock()
	defer cache.mu.Unlock()
	require.Empty(t, cache.tripped)
	require.Empty(t, cache.cooled[openAITextGuardTestModel])
	require.Equal(t, openAITextGuardModeDryRun, cache.state[openAITextGuardFakeKey(1102, openAITextGuardTestModel)].GuardMode)
}

func TestOpenAITextGuardRuntime_ModeSwitchDoesNotCountOldSamples(t *testing.T) {
	cache, repo, rl := newOpenAITextGuardTestRuntime(t, `{"enabled":true,"dry_run":true}`)

	// dry-run 期间积累的 8 条 ≥30s 样本：不写库（仅 would-trip）。
	for i := 0; i < 8; i++ {
		openAITextGuardFeed(rl, 1102, openAITextGuardTestModel, 31_000)
	}
	require.Empty(t, repo.snapshot())

	// 切到 live：第一个 live 样本触发模式重置并被忽略，旧 dry-run 样本不参与计数。
	cache.mu.Lock()
	cache.config = `{"enabled":true,"dry_run":false}`
	cache.mu.Unlock()
	resetOpenAITextGuardForTest()
	cache.mu.Lock()
	cache.config = `{"enabled":true,"dry_run":false}`
	cache.mu.Unlock()

	openAITextGuardFeed(rl, 1102, openAITextGuardTestModel, 31_000) // reset + ignored
	for i := 0; i < 7; i++ {
		openAITextGuardFeed(rl, 1102, openAITextGuardTestModel, 31_000) // count 1..7
	}
	require.Empty(t, repo.snapshot(), "old dry-run samples must not count after switching to live")

	openAITextGuardFeed(rl, 1102, openAITextGuardTestModel, 31_000) // count 8 -> trip
	require.Len(t, repo.snapshot(), 1, "fresh live samples still trip")
}

func TestOpenAITextGuardRuntime_CooldownBackoff(t *testing.T) {
	cache, repo, rl := newOpenAITextGuardTestRuntime(t, `{"enabled":true,"dry_run":false}`)
	nowMs := time.Now().UnixMilli()
	cache.state[openAITextGuardFakeKey(1102, openAITextGuardTestModel)] = OpenAITextGuardState{
		GuardMode:       openAITextGuardModeLive,
		Trips:           1,
		LastTripMs:      nowMs - 20*60*1000,
		CooldownUntilMs: nowMs - 1000,
	}

	for i := 0; i < 8; i++ {
		openAITextGuardFeed(rl, 1102, openAITextGuardTestModel, 31_000)
	}

	writes := repo.snapshot()
	require.Len(t, writes, 1)
	require.WithinDuration(t, time.Now().Add(10*time.Minute), writes[0].until, time.Minute, "second trip backs off to the 10-minute max")
	cache.mu.Lock()
	trips := cache.state[openAITextGuardFakeKey(1102, openAITextGuardTestModel)].Trips
	cache.mu.Unlock()
	require.Equal(t, 2, trips)

	// 冷却结束并连续健康满 30 分钟后，退避计数清零（下一次回到 5 分钟）。
	cache2, repo2, rl2 := newOpenAITextGuardTestRuntime(t, `{"enabled":true,"dry_run":false}`)
	cache2.mu.Lock()
	cache2.state[openAITextGuardFakeKey(1102, openAITextGuardTestModel)] = OpenAITextGuardState{
		GuardMode:       openAITextGuardModeLive,
		Trips:           3,
		LastTripMs:      nowMs - 60*60*1000,
		CooldownUntilMs: nowMs - 31*60*1000,
	}
	cache2.mu.Unlock()
	for i := 0; i < 8; i++ {
		openAITextGuardFeed(rl2, 1102, openAITextGuardTestModel, 31_000)
	}
	writes2 := repo2.snapshot()
	require.Len(t, writes2, 1)
	require.WithinDuration(t, time.Now().Add(5*time.Minute), writes2[0].until, time.Minute, "backoff resets after 30 healthy minutes")
}

func TestOpenAITextGuardRuntime_CooledCapAndWriteFailureRollback(t *testing.T) {
	t.Run("cooled cap blocks a third account", func(t *testing.T) {
		_, repo, rl := newOpenAITextGuardTestRuntime(t, `{"enabled":true,"dry_run":false}`)
		for _, accountID := range []int64{1102, 1049} {
			for i := 0; i < 8; i++ {
				openAITextGuardFeed(rl, accountID, openAITextGuardTestModel, 31_000)
			}
		}
		require.Len(t, repo.snapshot(), 2)

		for i := 0; i < 8; i++ {
			openAITextGuardFeed(rl, 1045, openAITextGuardTestModel, 31_000)
		}
		require.Len(t, repo.snapshot(), 2, "max_concurrent_cooled_per_model=2 blocks the third cooldown")
	})

	t.Run("db write failure releases tripped and cooled", func(t *testing.T) {
		cache, repo, rl := newOpenAITextGuardTestRuntime(t, `{"enabled":true,"dry_run":false}`)
		repo.writeErr = errors.New("db down")
		for i := 0; i < 8; i++ {
			openAITextGuardFeed(rl, 1102, openAITextGuardTestModel, 31_000)
		}
		require.Empty(t, repo.snapshot())
		cache.mu.Lock()
		defer cache.mu.Unlock()
		require.False(t, cache.tripped[openAITextGuardFakeKey(1102, openAITextGuardTestModel)], "tripped marker must be rolled back")
		require.Empty(t, cache.cooled[openAITextGuardTestModel], "cooled slot must be released")
	})
}

func TestOpenAITextGuardRuntime_FallsBackToLegacyWriter(t *testing.T) {
	resetOpenAITextGuardForTest()
	cache := newOpenAITextGuardFakeCache()
	cache.config = `{"enabled":true,"dry_run":false}`
	legacy := &openAITextGuardLegacyRepoStub{}
	rl := &RateLimitService{accountRepo: legacy, tempUnschedCache: cache}

	for i := 0; i < 8; i++ {
		openAITextGuardFeed(rl, 1102, openAITextGuardTestModel, 31_000)
	}

	legacy.mu.Lock()
	defer legacy.mu.Unlock()
	require.Len(t, legacy.writes, 1)
	require.Equal(t, openAITextRateLimitGuardReason, legacy.writes[0].reason)
}

func TestOpenAITextGuardRuntime_429FastChannel(t *testing.T) {
	newService := func(rl *RateLimitService) *OpenAIGatewayService {
		return &OpenAIGatewayService{rateLimitService: rl}
	}
	apiKeyAccount := func() *Account {
		return &Account{ID: 1102, Platform: PlatformOpenAI, Type: AccountTypeAPIKey}
	}

	t.Run("api key without reset info is cooled for the 429 cooldown", func(t *testing.T) {
		_, repo, rl := newOpenAITextGuardTestRuntime(t, `{"enabled":true,"dry_run":false}`)
		newService(rl).observeOpenAITextRateLimit429(context.Background(), apiKeyAccount(), []string{openAITextGuardTestModel}, http.Header{}, []byte(`{"error":{"message":"Upstream rate limit exceeded"}}`))

		writes := repo.snapshot()
		require.Len(t, writes, 1)
		require.Equal(t, openAITextGuardTestModel, writes[0].scope)
		require.WithinDuration(t, time.Now().Add(120*time.Second), writes[0].until, 30*time.Second)
	})

	t.Run("oauth accounts are never written", func(t *testing.T) {
		_, repo, rl := newOpenAITextGuardTestRuntime(t, `{"enabled":true,"dry_run":false}`)
		oauth := &Account{ID: 1102, Platform: PlatformOpenAI, Type: AccountTypeOAuth}
		newService(rl).observeOpenAITextRateLimit429(context.Background(), oauth, []string{openAITextGuardTestModel}, http.Header{}, []byte(`{"error":{"message":"rate limited"}}`))
		require.Empty(t, repo.snapshot())
	})

	t.Run("explicit reset info is left to the existing 429 handling", func(t *testing.T) {
		_, repo, rl := newOpenAITextGuardTestRuntime(t, `{"enabled":true,"dry_run":false}`)
		body := []byte(`{"error":{"type":"usage_limit_reached","resets_at":4102444800}}`)
		newService(rl).observeOpenAITextRateLimit429(context.Background(), apiKeyAccount(), []string{openAITextGuardTestModel}, http.Header{}, body)
		require.Empty(t, repo.snapshot())
	})

	t.Run("pool mode and dry run are skipped", func(t *testing.T) {
		_, repo, rl := newOpenAITextGuardTestRuntime(t, `{"enabled":true,"dry_run":false}`)
		pool := apiKeyAccount()
		pool.Credentials = map[string]any{"pool_mode": true}
		newService(rl).observeOpenAITextRateLimit429(context.Background(), pool, []string{openAITextGuardTestModel}, http.Header{}, []byte(`{}`))
		require.Empty(t, repo.snapshot())

		_, dryRepo, dryRl := newOpenAITextGuardTestRuntime(t, `{"enabled":true,"dry_run":true}`)
		newService(dryRl).observeOpenAITextRateLimit429(context.Background(), apiKeyAccount(), []string{openAITextGuardTestModel}, http.Header{}, []byte(`{}`))
		require.Empty(t, dryRepo.snapshot())
	})

	t.Run("non text models are skipped", func(t *testing.T) {
		_, repo, rl := newOpenAITextGuardTestRuntime(t, `{"enabled":true,"dry_run":false}`)
		newService(rl).observeOpenAITextRateLimit429(context.Background(), apiKeyAccount(), []string{"gpt-image-2.5-flare"}, http.Header{}, []byte(`{}`))
		require.Empty(t, repo.snapshot())
	})
}

func TestOpenAITextGuardRuntime_MinAvailableAccountsProtection(t *testing.T) {
	_, repo, rl := newOpenAITextGuardTestRuntime(t, `{"enabled":true,"dry_run":false}`)
	// Simulate a small pool: 2 available before this trip => after trip 1 < min(2), must skip.
	repo.availableAccounts = 2
	for i := 0; i < 8; i++ {
		openAITextGuardFeed(rl, 1102, openAITextGuardTestModel, 31_000)
	}
	require.Empty(t, repo.snapshot(), "min available accounts floor must prevent cooling the last-but-one account")

	// 3 available before => after trip 2 == min(2), allowed.
	repo.availableAccounts = 3
	openAITextGuardFeed(rl, 1102, openAITextGuardTestModel, 31_000)
	require.Len(t, repo.snapshot(), 1)
}

func TestOpenAITextGuardRuntime_ClearAccountHook(t *testing.T) {
	cache, repo, rl := newOpenAITextGuardTestRuntime(t, `{"enabled":true,"dry_run":false}`)

	for i := 0; i < 8; i++ {
		openAITextGuardFeed(rl, 1102, openAITextGuardTestModel, 31_000)
	}
	require.Len(t, repo.snapshot(), 1)

	runOpenAITextGuardAccountCleared(context.Background(), 1102)

	cache.mu.Lock()
	defer cache.mu.Unlock()
	require.Empty(t, cache.state[openAITextGuardFakeKey(1102, openAITextGuardTestModel)])
	require.False(t, cache.tripped[openAITextGuardFakeKey(1102, openAITextGuardTestModel)])
	require.Empty(t, cache.cooled[openAITextGuardTestModel])
	require.Empty(t, cache.acctModels[1102])
}
