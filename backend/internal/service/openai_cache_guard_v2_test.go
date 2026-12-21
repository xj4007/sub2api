package service

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// ---------------------------------------------------------------------------
// v2 测试替身
// ---------------------------------------------------------------------------

type openAICacheGuardV2Bucket struct {
	n      int
	prompt int64
	cache  int64
	low    int
}

type openAICacheGuardV2SessionState struct {
	lastTs int64
	count  int
}

type openAICacheGuardV2TempUnschedCall struct {
	accountID int64
	until     time.Time
	state     *TempUnschedState
}

type openAICacheGuardV2TestCache struct {
	mu     sync.Mutex
	config string

	// v1 会话级状态
	v1Sessions map[string]OpenAICacheGuardSessionSnapshot
	v1Calls    int

	// v2 账号级状态
	v2Sessions map[string]*openAICacheGuardV2SessionState
	buckets    map[int64]map[int64]*openAICacheGuardV2Bucket
	members    map[int64]map[string]int64
	pending    map[int64]int64
	stopped    map[int64]bool
	counted    int
	cold       int
	capped     int
	resets     int

	tempUnsched []openAICacheGuardV2TempUnschedCall
}

func newOpenAICacheGuardV2TestCache(config string) *openAICacheGuardV2TestCache {
	return &openAICacheGuardV2TestCache{
		config:     config,
		v1Sessions: make(map[string]OpenAICacheGuardSessionSnapshot),
		v2Sessions: make(map[string]*openAICacheGuardV2SessionState),
		buckets:    make(map[int64]map[int64]*openAICacheGuardV2Bucket),
		members:    make(map[int64]map[string]int64),
		pending:    make(map[int64]int64),
		stopped:    make(map[int64]bool),
	}
}

func (c *openAICacheGuardV2TestCache) SetTempUnsched(_ context.Context, accountID int64, state *TempUnschedState) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.tempUnsched = append(c.tempUnsched, openAICacheGuardV2TempUnschedCall{accountID: accountID, until: time.Unix(state.UntilUnix, 0), state: state})
	return nil
}

func (c *openAICacheGuardV2TestCache) GetTempUnsched(context.Context, int64) (*TempUnschedState, error) {
	return nil, nil
}

func (c *openAICacheGuardV2TestCache) DeleteTempUnsched(context.Context, int64) error { return nil }

func (c *openAICacheGuardV2TestCache) GetOpenAICacheGuardConfig(context.Context) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.config, nil
}

func (c *openAICacheGuardV2TestCache) RecordOpenAICacheGuardSessionRequest(
	_ context.Context,
	accountID int64,
	modelKey, sessionID string,
	promptTokens, cacheReadTokens int64,
	maxRequests, _ int,
) (OpenAICacheGuardSessionSnapshot, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.v1Calls++
	key := fmt.Sprintf("%d|%s|%s", accountID, modelKey, sessionID)
	st := c.v1Sessions[key]
	st.Count++
	if st.Count <= maxRequests {
		st.PromptTokens += promptTokens
		st.CacheReadTokens += cacheReadTokens
		c.v1Sessions[key] = st
		return st, nil
	}
	c.v1Sessions[key] = st
	return OpenAICacheGuardSessionSnapshot{Count: st.Count}, nil
}

func (c *openAICacheGuardV2TestCache) RecordOpenAICacheGuardAccountSample(
	_ context.Context,
	accountID int64,
	modelKey, sessionID string,
	promptTokens, cacheReadTokens, nowUnix int64,
	idleGapSeconds, sessionCap, lowPermille, _, _, _, bucketSeconds int,
) (bool, bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	key := fmt.Sprintf("%d|%s|%s", accountID, modelKey, sessionID)
	state := c.v2Sessions[key]
	if state == nil {
		state = &openAICacheGuardV2SessionState{}
		c.v2Sessions[key] = state
	}
	warm := state.lastTs > 0 && nowUnix-state.lastTs <= int64(idleGapSeconds)
	state.lastTs = nowUnix
	if !warm {
		c.cold++
		return false, false, nil
	}
	state.count++
	if state.count > sessionCap {
		c.capped++
		return true, false, nil
	}

	bucketIndex := nowUnix / int64(bucketSeconds)
	if c.buckets[accountID] == nil {
		c.buckets[accountID] = make(map[int64]*openAICacheGuardV2Bucket)
	}
	bucket := c.buckets[accountID][bucketIndex]
	if bucket == nil {
		bucket = &openAICacheGuardV2Bucket{}
		c.buckets[accountID][bucketIndex] = bucket
	}
	bucket.n++
	bucket.prompt += promptTokens
	bucket.cache += cacheReadTokens
	if promptTokens > 0 && cacheReadTokens*1000 < promptTokens*int64(lowPermille) {
		bucket.low++
	}

	if c.members[accountID] == nil {
		c.members[accountID] = make(map[string]int64)
	}
	c.members[accountID][key] = nowUnix
	c.counted++
	return true, true, nil
}

func (c *openAICacheGuardV2TestCache) GetOpenAICacheGuardAccountWindow(
	_ context.Context,
	accountID, nowUnix int64,
	windowSeconds, bucketSeconds int,
) (OpenAICacheGuardAccountSnapshot, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	var out OpenAICacheGuardAccountSnapshot
	endIdx := nowUnix / int64(bucketSeconds)
	startIdx := (nowUnix - int64(windowSeconds)) / int64(bucketSeconds)
	for idx, bucket := range c.buckets[accountID] {
		if idx < startIdx || idx > endIdx {
			continue
		}
		out.Samples += bucket.n
		out.PromptTokens += bucket.prompt
		out.CacheReadTokens += bucket.cache
		out.LowHitSamples += bucket.low
	}
	cutoff := nowUnix - int64(windowSeconds)
	for _, ts := range c.members[accountID] {
		if ts > cutoff {
			out.Sessions++
		}
	}
	return out, nil
}

func (c *openAICacheGuardV2TestCache) ResetOpenAICacheGuardAccountWindow(
	_ context.Context,
	accountID, nowUnix int64,
	windowSeconds, bucketSeconds int,
) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	startIdx := (nowUnix - int64(windowSeconds)) / int64(bucketSeconds)
	endIdx := nowUnix / int64(bucketSeconds)
	for idx := range c.buckets[accountID] {
		if idx >= startIdx && idx <= endIdx {
			delete(c.buckets[accountID], idx)
		}
	}
	delete(c.members, accountID)
	c.resets++
	return nil
}

func (c *openAICacheGuardV2TestCache) SetOpenAICacheGuardAccountStopped(_ context.Context, accountID int64, _ int) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.stopped[accountID] = true
	return nil
}

func (c *openAICacheGuardV2TestCache) IsOpenAICacheGuardAccountStopped(_ context.Context, accountID int64) (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.stopped[accountID], nil
}

func (c *openAICacheGuardV2TestCache) GetOpenAICacheGuardAccountPending(_ context.Context, accountID int64) (int64, bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	at, ok := c.pending[accountID]
	return at, ok, nil
}

func (c *openAICacheGuardV2TestCache) SetOpenAICacheGuardAccountPending(_ context.Context, accountID, atUnix int64, _ int) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.pending[accountID] = atUnix
	return nil
}

func (c *openAICacheGuardV2TestCache) DeleteOpenAICacheGuardAccountPending(_ context.Context, accountID int64) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.pending, accountID)
	return nil
}

func (c *openAICacheGuardV2TestCache) TryAcquireOpenAICacheGuardAccountEval(context.Context, int64, int) (bool, error) {
	return true, nil
}

func (c *openAICacheGuardV2TestCache) counters() (counted, cold, capped, v1Calls int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.counted, c.cold, c.capped, c.v1Calls
}

type openAICacheGuardV2TempUnschedRecord struct {
	id     int64
	until  time.Time
	reason string
}

type openAICacheGuardV2RepoStub struct {
	AccountRepository
	mu           sync.Mutex
	stops        []int64
	tempUnsched  []openAICacheGuardV2TempUnschedRecord
	schedulableE error
	tempErr      error
}

func (s *openAICacheGuardV2RepoStub) SetSchedulable(_ context.Context, id int64, schedulable bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.schedulableE != nil {
		return s.schedulableE
	}
	if !schedulable {
		s.stops = append(s.stops, id)
	}
	return nil
}

func (s *openAICacheGuardV2RepoStub) SetTempUnschedulable(_ context.Context, id int64, until time.Time, reason string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.tempErr != nil {
		return s.tempErr
	}
	s.tempUnsched = append(s.tempUnsched, openAICacheGuardV2TempUnschedRecord{id: id, until: until, reason: reason})
	return nil
}

func (s *openAICacheGuardV2RepoStub) snapshot() ([]int64, []openAICacheGuardV2TempUnschedRecord) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]int64(nil), s.stops...), append([]openAICacheGuardV2TempUnschedRecord(nil), s.tempUnsched...)
}

func newOpenAICacheGuardV2Runtime(t *testing.T, config string) (*openAICacheGuardV2TestCache, *openAICacheGuardV2RepoStub, *RateLimitService) {
	t.Helper()
	resetOpenAICacheGuardForTest()
	cache := newOpenAICacheGuardV2TestCache(config)
	repo := &openAICacheGuardV2RepoStub{}
	rl := &RateLimitService{accountRepo: repo, tempUnschedCache: cache}
	return cache, repo, rl
}

func setOpenAICacheGuardClock(t *testing.T, at time.Time) {
	t.Helper()
	previous := openAICacheGuardNow
	openAICacheGuardNow = func() time.Time { return at }
	t.Cleanup(func() { openAICacheGuardNow = previous })
}

// feedOpenAICacheGuardV2Samples 每个会话投喂 perSession 笔（首笔冷启动，其余 warm）。
func feedOpenAICacheGuardV2Samples(rl *RateLimitService, batch string, sessions, perSession int, prompt, cache int64) {
	for s := 0; s < sessions; s++ {
		sessionID := fmt.Sprintf("v2-%s-session-%d", batch, s)
		for i := 0; i < perSession; i++ {
			feedOpenAICacheGuard(rl, openAICacheGuardEventOpts{
				account: 1044,
				session: sessionID,
				prompt:  prompt,
				cache:   cache,
			})
		}
	}
}

const openAICacheGuardV2Config = `{"enabled":true,"dry_run":false,"mode":"account_v2"}`

// ---------------------------------------------------------------------------
// 纯函数与配置
// ---------------------------------------------------------------------------

func TestShouldStopOpenAICacheGuardAccount(t *testing.T) {
	cfg := defaultOpenAICacheGuardSettings()
	cfg.Mode = openAICacheGuardModeAccountV2

	base := OpenAICacheGuardAccountSnapshot{
		Samples:         60,
		Sessions:        6,
		PromptTokens:    600_000,
		CacheReadTokens: 480_000, // 80%
		LowHitSamples:   18,      // 30%
	}

	t.Run("meets both conditions", func(t *testing.T) {
		hitRate, lowFraction, stop := shouldStopOpenAICacheGuardAccount(base, cfg)
		require.True(t, stop)
		require.InDelta(t, 0.80, hitRate, 1e-9)
		require.InDelta(t, 0.30, lowFraction, 1e-9)
	})

	t.Run("hit rate at threshold does not stop", func(t *testing.T) {
		snapshot := base
		snapshot.CacheReadTokens = 510_000 // exactly 85%
		_, _, stop := shouldStopOpenAICacheGuardAccount(snapshot, cfg)
		require.False(t, stop)
	})

	t.Run("low fraction below threshold does not stop", func(t *testing.T) {
		snapshot := base
		snapshot.CacheReadTokens = 300_000 // 50%
		snapshot.LowHitSamples = 11        // 18.3%
		_, _, stop := shouldStopOpenAICacheGuardAccount(snapshot, cfg)
		require.False(t, stop)
	})

	t.Run("too few samples or sessions", func(t *testing.T) {
		snapshot := base
		snapshot.Samples = cfg.AccountMinSamples - 1
		_, _, stop := shouldStopOpenAICacheGuardAccount(snapshot, cfg)
		require.False(t, stop)

		snapshot = base
		snapshot.Sessions = cfg.AccountMinSessions - 1
		_, _, stop = shouldStopOpenAICacheGuardAccount(snapshot, cfg)
		require.False(t, stop)
	})

	t.Run("zero cache is not a stop", func(t *testing.T) {
		snapshot := base
		snapshot.CacheReadTokens = 0
		snapshot.LowHitSamples = snapshot.Samples
		_, _, stop := shouldStopOpenAICacheGuardAccount(snapshot, cfg)
		require.False(t, stop)
	})
}

func TestParseOpenAICacheGuardSettingsV2(t *testing.T) {
	cfg, err := parseOpenAICacheGuardSettings(`{"enabled":true,"dry_run":false,"mode":"account_v2"}`)
	require.NoError(t, err)
	require.True(t, cfg.Enabled)
	require.False(t, cfg.DryRun)
	require.Equal(t, openAICacheGuardModeAccountV2, cfg.Mode)
	require.Equal(t, 7*24*time.Hour, cfg.AccountWindow)
	require.Equal(t, 20, cfg.AccountSessionCap)
	require.Equal(t, 50, cfg.AccountMinSamples)
	require.Equal(t, 5, cfg.AccountMinSessions)
	require.InDelta(t, 0.85, cfg.AccountMinCacheHitRate, 1e-9)
	require.InDelta(t, 0.80, cfg.AccountLowHitRate, 1e-9)
	require.InDelta(t, 0.20, cfg.AccountMinLowFraction, 1e-9)
	require.Equal(t, 10*time.Minute, cfg.IdleGap)
	require.Equal(t, 6*time.Hour, cfg.ConfirmAfter)
	require.Equal(t, 30*time.Minute, cfg.TempUnschedDuration)

	custom, err := parseOpenAICacheGuardSettings(`{"mode":"account_v2","account_window_seconds":86400,"account_session_cap":5,"account_min_samples":30,"account_min_sessions":3,"account_min_cache_hit_rate":0.9,"account_min_low_fraction":0.25,"idle_gap_seconds":300,"confirm_seconds":3600,"temp_unsched_seconds":900,"eval_interval_seconds":120}`)
	require.NoError(t, err)
	require.Equal(t, 24*time.Hour, custom.AccountWindow)
	require.Equal(t, 5, custom.AccountSessionCap)
	require.Equal(t, 30, custom.AccountMinSamples)
	require.Equal(t, 3, custom.AccountMinSessions)
	require.InDelta(t, 0.9, custom.AccountMinCacheHitRate, 1e-9)
	require.InDelta(t, 0.25, custom.AccountMinLowFraction, 1e-9)
	require.Equal(t, 5*time.Minute, custom.IdleGap)
	require.Equal(t, time.Hour, custom.ConfirmAfter)
	require.Equal(t, 15*time.Minute, custom.TempUnschedDuration)
	require.Equal(t, 2*time.Minute, custom.EvalInterval)

	unknown, err := parseOpenAICacheGuardSettings(`{"mode":"nonsense"}`)
	require.NoError(t, err)
	require.Equal(t, openAICacheGuardModeSessionV1, unknown.Mode, "unknown mode falls back to v1")

	legacy, err := parseOpenAICacheGuardSettings(`{"enabled":true}`)
	require.NoError(t, err)
	require.Equal(t, openAICacheGuardModeSessionV1, legacy.Mode, "missing mode keeps v1 behaviour")
}

// ---------------------------------------------------------------------------
// 运行时
// ---------------------------------------------------------------------------

func TestOpenAICacheGuardV2_SessionRuleOnlyObserves(t *testing.T) {
	cache, repo, rl := newOpenAICacheGuardV2Runtime(t, openAICacheGuardV2Config)
	setOpenAICacheGuardClock(t, time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC))

	for i := 0; i < 10; i++ {
		feedOpenAICacheGuard(rl, openAICacheGuardEventOpts{account: 1044, session: "s1", prompt: 10_000, cache: 1_000})
	}

	stops, tempUnsched := repo.snapshot()
	require.Empty(t, stops, "v2 must not stop an account from a single session")
	require.Empty(t, tempUnsched)

	counted, cold, _, v1Calls := cache.counters()
	require.Equal(t, 10, v1Calls, "session-level samples are still recorded for observation")
	require.Equal(t, 1, cold, "the first request of a session is a cold start")
	require.Equal(t, 9, counted, "only warm requests enter the account window")
}

func TestOpenAICacheGuardV2_HealthyAccountIsNotStopped(t *testing.T) {
	_, repo, rl := newOpenAICacheGuardV2Runtime(t, openAICacheGuardV2Config)
	setOpenAICacheGuardClock(t, time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC))

	feedOpenAICacheGuardV2Samples(rl, "healthy", 6, 13, 10_000, 9_600)

	stops, tempUnsched := repo.snapshot()
	require.Empty(t, stops)
	require.Empty(t, tempUnsched)
}

func TestOpenAICacheGuardV2_TempUnschedThenHardStop(t *testing.T) {
	cache, repo, rl := newOpenAICacheGuardV2Runtime(t, openAICacheGuardV2Config)
	base := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	setOpenAICacheGuardClock(t, base)

	// 6 个会话 × 12 笔 warm = 72 笔，命中率 10%，低命中占比 100%。
	feedOpenAICacheGuardV2Samples(rl, "b1", 6, 13, 10_000, 1_000)

	stops, tempUnsched := repo.snapshot()
	require.Empty(t, stops, "the first breach only applies a temporary hold")
	require.Len(t, tempUnsched, 1)
	require.Equal(t, int64(1044), tempUnsched[0].id)
	require.Equal(t, base.Add(30*time.Minute).Unix(), tempUnsched[0].until.Unix())
	require.Contains(t, tempUnsched[0].reason, "openai_cache_guard_v2")
	require.Len(t, cache.tempUnsched, 1, "the runtime temp-unsched cache is updated too")

	// 确认窗口内复评仍达标：不硬停。
	setOpenAICacheGuardClock(t, base.Add(2*time.Hour))
	feedOpenAICacheGuardV2Samples(rl, "b2", 6, 13, 10_000, 1_000)
	stops, tempUnsched = repo.snapshot()
	require.Empty(t, stops)
	require.Len(t, tempUnsched, 1, "no second temporary hold inside the confirm window")

	// 超过 confirm_seconds 仍达标：硬停、清掉待确认标记并清空窗口。
	setOpenAICacheGuardClock(t, base.Add(7*time.Hour))
	feedOpenAICacheGuardV2Samples(rl, "b3", 6, 13, 10_000, 1_000)
	stops, tempUnsched = repo.snapshot()
	require.Equal(t, []int64{1044}, stops)
	require.Len(t, tempUnsched, 1, "in-flight samples must not re-stage after the hard stop")

	cache.mu.Lock()
	_, hasPending := cache.pending[1044]
	resets := cache.resets
	stopped := cache.stopped[1044]
	cache.mu.Unlock()
	require.False(t, hasPending, "pending marker is cleared after the hard stop")
	require.Equal(t, 1, resets, "the window is reset once after the hard stop")
	require.True(t, stopped, "a short suppression marker is set after the hard stop")

	after, err := cache.GetOpenAICacheGuardAccountWindow(context.Background(), 1044, base.Add(7*time.Hour).Unix(), 7*24*3600, 3600)
	require.NoError(t, err)
	require.Less(t, after.Samples, 100, "the reset cleared the samples from before the hard stop")
}

func TestOpenAICacheGuardV2_RecoveryClearsPending(t *testing.T) {
	// 用 1 小时窗口，让停调前的坏样本在复评前滑出窗口。
	cache, repo, rl := newOpenAICacheGuardV2Runtime(t, `{"enabled":true,"dry_run":false,"mode":"account_v2","account_window_seconds":3600}`)
	base := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	setOpenAICacheGuardClock(t, base)

	feedOpenAICacheGuardV2Samples(rl, "bad", 6, 13, 10_000, 1_000)
	stops, tempUnsched := repo.snapshot()
	require.Len(t, tempUnsched, 1)
	require.Empty(t, stops)

	// 8 小时后窗口里只剩新的健康样本：不再达标，待确认标记被清掉。
	setOpenAICacheGuardClock(t, base.Add(8*time.Hour))
	feedOpenAICacheGuardV2Samples(rl, "good", 6, 13, 10_000, 9_900)

	cache.mu.Lock()
	_, hasPending := cache.pending[1044]
	cache.mu.Unlock()
	require.False(t, hasPending, "a healthy window clears the pending marker")

	stops, _ = repo.snapshot()
	require.Empty(t, stops)
}

func TestOpenAICacheGuardV2_DryRunDoesNotWrite(t *testing.T) {
	cache, repo, rl := newOpenAICacheGuardV2Runtime(t, `{"enabled":true,"dry_run":true,"mode":"account_v2"}`)
	setOpenAICacheGuardClock(t, time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC))

	feedOpenAICacheGuardV2Samples(rl, "dry", 6, 13, 10_000, 1_000)

	stops, tempUnsched := repo.snapshot()
	require.Empty(t, stops)
	require.Empty(t, tempUnsched)
	require.Empty(t, cache.tempUnsched)

	cache.mu.Lock()
	_, hasPending := cache.pending[1044]
	cache.mu.Unlock()
	require.False(t, hasPending, "dry run must not leave a pending marker")
}

func TestOpenAICacheGuardV2_SampleGatesAndSessionCap(t *testing.T) {
	cache, repo, rl := newOpenAICacheGuardV2Runtime(t, openAICacheGuardV2Config)
	setOpenAICacheGuardClock(t, time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC))

	// 只有 2 个会话：达不到 min_sessions，不应触发。
	feedOpenAICacheGuardV2Samples(rl, "few", 2, 40, 10_000, 1_000)
	stops, tempUnsched := repo.snapshot()
	require.Empty(t, stops)
	require.Empty(t, tempUnsched)

	// 单会话超过封顶的样本不计入窗口。
	feedOpenAICacheGuardV2Samples(rl, "cap", 1, 40, 10_000, 1_000)
	counted, cold, capped, _ := cache.counters()
	require.Equal(t, 60, counted, "每个会话最多计 20 笔：2×20 + 1×20")
	require.Equal(t, 3, cold, "三个会话各有一笔冷启动")
	require.Equal(t, 57, capped, "超出封顶的样本被丢弃：2×19 + 1×19")
}

func TestOpenAICacheGuardV2_LegacyModeStillStops(t *testing.T) {
	_, repo, rl := newOpenAICacheGuardV2Runtime(t, `{"enabled":true,"dry_run":false}`)
	setOpenAICacheGuardClock(t, time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC))

	for i := 0; i < 10; i++ {
		feedOpenAICacheGuard(rl, openAICacheGuardEventOpts{account: 1044, session: "legacy", prompt: 10_000, cache: 1_000})
	}

	stops, tempUnsched := repo.snapshot()
	require.Equal(t, []int64{1044}, stops, "v1 mode keeps stopping on the session rule")
	require.Empty(t, tempUnsched)
}
