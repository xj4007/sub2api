package service

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// ---------------------------------------------------------------------------
// burst 测试替身
// ---------------------------------------------------------------------------

type openAICacheGuardBurstSessionState struct {
	ts  int64
	run int
}

type openAICacheGuardBurstTempUnschedCall struct {
	accountID int64
	until     time.Time
	state     *TempUnschedState
}

type openAICacheGuardBurstTestCache struct {
	mu     sync.Mutex
	config string

	sessions map[string]*openAICacheGuardBurstSessionState
	paused   map[int64]int64
	calls    int
	v1Calls  int

	tempUnsched []openAICacheGuardBurstTempUnschedCall
}

func newOpenAICacheGuardBurstTestCache(config string) *openAICacheGuardBurstTestCache {
	return &openAICacheGuardBurstTestCache{
		config:   config,
		sessions: make(map[string]*openAICacheGuardBurstSessionState),
		paused:   make(map[int64]int64),
	}
}

func (c *openAICacheGuardBurstTestCache) SetTempUnsched(_ context.Context, accountID int64, state *TempUnschedState) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.tempUnsched = append(c.tempUnsched, openAICacheGuardBurstTempUnschedCall{accountID: accountID, until: time.Unix(state.UntilUnix, 0), state: state})
	return nil
}

func (c *openAICacheGuardBurstTestCache) GetTempUnsched(context.Context, int64) (*TempUnschedState, error) {
	return nil, nil
}

func (c *openAICacheGuardBurstTestCache) DeleteTempUnsched(context.Context, int64) error { return nil }

func (c *openAICacheGuardBurstTestCache) GetOpenAICacheGuardConfig(context.Context) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.config, nil
}

func (c *openAICacheGuardBurstTestCache) RecordOpenAICacheGuardSessionRequest(
	_ context.Context,
	accountID int64,
	modelKey, sessionID string,
	promptTokens, cacheReadTokens int64,
	maxRequests, _ int,
) (OpenAICacheGuardSessionSnapshot, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.v1Calls++
	return OpenAICacheGuardSessionSnapshot{Count: c.v1Calls}, nil
}

func (c *openAICacheGuardBurstTestCache) RecordOpenAICacheGuardBurstTurn(
	_ context.Context,
	accountID int64,
	modelKey, sessionID string,
	qualifies bool,
	nowUnix int64,
	idleGapSeconds, resetAtTurns, _ int,
) (bool, int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls++
	key := fmt.Sprintf("%d|%s|%s", accountID, modelKey, sessionID)
	state := c.sessions[key]
	if state == nil {
		state = &openAICacheGuardBurstSessionState{}
		c.sessions[key] = state
	}
	warm := state.ts > 0 && nowUnix-state.ts <= int64(idleGapSeconds)
	state.ts = nowUnix
	if !warm {
		state.run = 0
		return false, 0, nil
	}
	if !qualifies {
		state.run = 0
		return true, 0, nil
	}
	state.run++
	run := state.run
	if run >= resetAtTurns {
		state.run = 0
	}
	return true, run, nil
}

func (c *openAICacheGuardBurstTestCache) TryAcquireOpenAICacheGuardBurstPause(_ context.Context, accountID int64, ttlSeconds int) (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := openAICacheGuardNow().Unix()
	if until, ok := c.paused[accountID]; ok && until > now {
		return false, nil
	}
	c.paused[accountID] = now + int64(ttlSeconds)
	return true, nil
}

func (c *openAICacheGuardBurstTestCache) DeleteOpenAICacheGuardBurstPause(_ context.Context, accountID int64) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.paused, accountID)
	return nil
}

func (c *openAICacheGuardBurstTestCache) burstCalls() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.calls
}

type openAICacheGuardBurstTempUnschedRecord struct {
	id     int64
	until  time.Time
	reason string
}

type openAICacheGuardBurstRepoStub struct {
	AccountRepository
	mu          sync.Mutex
	tempUnsched []openAICacheGuardBurstTempUnschedRecord
	stops       []int64
	available   int
	tempErr     error
}

func (s *openAICacheGuardBurstRepoStub) SetTempUnschedulable(_ context.Context, id int64, until time.Time, reason string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.tempErr != nil {
		return s.tempErr
	}
	s.tempUnsched = append(s.tempUnsched, openAICacheGuardBurstTempUnschedRecord{id: id, until: until, reason: reason})
	return nil
}

func (s *openAICacheGuardBurstRepoStub) SetSchedulable(_ context.Context, id int64, schedulable bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !schedulable {
		s.stops = append(s.stops, id)
	}
	return nil
}

func (s *openAICacheGuardBurstRepoStub) CountOpenAITextGuardSchedulableAccounts(context.Context, string) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.available > 0 {
		return s.available, nil
	}
	return 100, nil
}

func (s *openAICacheGuardBurstRepoStub) snapshot() ([]openAICacheGuardBurstTempUnschedRecord, []int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]openAICacheGuardBurstTempUnschedRecord(nil), s.tempUnsched...), append([]int64(nil), s.stops...)
}

func newOpenAICacheGuardBurstRuntime(t *testing.T, config string) (*openAICacheGuardBurstTestCache, *openAICacheGuardBurstRepoStub, *RateLimitService) {
	t.Helper()
	resetOpenAICacheGuardForTest()
	cache := newOpenAICacheGuardBurstTestCache(config)
	repo := &openAICacheGuardBurstRepoStub{}
	rl := &RateLimitService{accountRepo: repo, tempUnschedCache: cache}
	return cache, repo, rl
}

// burstLiveConfig：全局 dry_run=true 让 v1 只观测；burst 规则自身 dry_run=false。
const openAICacheGuardBurstLiveConfig = `{"enabled":true,"dry_run":true,"burst_enabled":true,"burst_dry_run":false}`

func feedOpenAICacheGuardBurst(rl *RateLimitService, session string, uncached, cacheRead int64) {
	openAICacheGuard.process(openAICacheGuardEvent{
		accountID:       1142,
		model:           "gpt-6.2-astra",
		sessionID:       session,
		userAgent:       "deepseek-harness/0.3.0-rc.4",
		groupIDs:        []int64{5},
		promptTokens:    uncached + cacheRead,
		cacheReadTokens: cacheRead,
		uncachedTokens:  uncached,
		rl:              rl,
	})
}

// ---------------------------------------------------------------------------
// 配置与纯函数
// ---------------------------------------------------------------------------

func TestParseOpenAICacheGuardSettingsBurst(t *testing.T) {
	t.Run("defaults keep burst disabled and hard stop enabled", func(t *testing.T) {
		cfg, err := parseOpenAICacheGuardSettings("")
		require.NoError(t, err)
		require.False(t, cfg.BurstEnabled)
		require.True(t, cfg.BurstDryRun)
		require.Equal(t, 10, cfg.BurstTurns)
		require.Equal(t, 8000, cfg.BurstMinUncachedTokens)
		require.InDelta(t, 0.80, cfg.BurstMaxHitRate, 1e-9)
		require.Equal(t, 30*time.Minute, cfg.BurstTempUnsched)
		require.Equal(t, 0, cfg.BurstMinAvailableAccounts)
		require.True(t, cfg.AccountHardStopEnabled)
	})

	t.Run("overrides are clamped", func(t *testing.T) {
		cfg, err := parseOpenAICacheGuardSettings(`{"burst_enabled":true,"burst_dry_run":false,"burst_turns":999,"burst_min_uncached_tokens":-5,"burst_max_hit_rate":2,"burst_temp_unsched_seconds":1,"burst_min_available_accounts":3,"account_hard_stop_enabled":false}`)
		require.NoError(t, err)
		require.True(t, cfg.BurstEnabled)
		require.False(t, cfg.BurstDryRun)
		require.Equal(t, 100, cfg.BurstTurns)
		require.Equal(t, 0, cfg.BurstMinUncachedTokens)
		require.Equal(t, 1.0, cfg.BurstMaxHitRate)
		require.Equal(t, 60*time.Second, cfg.BurstTempUnsched)
		require.Equal(t, 3, cfg.BurstMinAvailableAccounts)
		require.False(t, cfg.AccountHardStopEnabled)
	})

	t.Run("existing config without burst fields is unchanged", func(t *testing.T) {
		cfg, err := parseOpenAICacheGuardSettings(`{"enabled":true,"dry_run":false,"mode":"account_v2"}`)
		require.NoError(t, err)
		require.True(t, cfg.Enabled)
		require.False(t, cfg.DryRun)
		require.Equal(t, openAICacheGuardModeAccountV2, cfg.Mode)
		require.False(t, cfg.BurstEnabled)
		require.True(t, cfg.AccountHardStopEnabled)
	})
}

func TestOpenAICacheGuardBurstTurnQualifies(t *testing.T) {
	cfg := defaultOpenAICacheGuardSettings()

	t.Run("big uncached input with low hit qualifies", func(t *testing.T) {
		hitRate, ok := openAICacheGuardBurstTurnQualifies(17_000, 20_000, 37_000, cfg)
		require.True(t, ok)
		require.InDelta(t, 20_000.0/37_000.0, hitRate, 1e-9)
	})

	t.Run("zero cache never qualifies", func(t *testing.T) {
		_, ok := openAICacheGuardBurstTurnQualifies(30_000, 0, 30_000, cfg)
		require.False(t, ok)
	})

	t.Run("small uncached input does not qualify", func(t *testing.T) {
		_, ok := openAICacheGuardBurstTurnQualifies(7_999, 20_000, 27_999, cfg)
		require.False(t, ok)
	})

	t.Run("hit rate at threshold does not qualify", func(t *testing.T) {
		_, ok := openAICacheGuardBurstTurnQualifies(8_000, 32_000, 40_000, cfg)
		require.False(t, ok)
	})

	t.Run("boundary values qualify", func(t *testing.T) {
		_, ok := openAICacheGuardBurstTurnQualifies(8_000, 31_999, 39_999, cfg)
		require.True(t, ok)
	})

	t.Run("zero prompt tokens does not qualify", func(t *testing.T) {
		_, ok := openAICacheGuardBurstTurnQualifies(0, 0, 0, cfg)
		require.False(t, ok)
	})
}

// ---------------------------------------------------------------------------
// 运行时
// ---------------------------------------------------------------------------

func TestOpenAICacheGuardBurstRuntime_DisabledByDefault(t *testing.T) {
	cache, repo, rl := newOpenAICacheGuardBurstRuntime(t, `{"enabled":true,"dry_run":true}`)
	for i := 0; i < 20; i++ {
		feedOpenAICacheGuardBurst(rl, "s1", 17_000, 20_000)
	}
	temp, stops := repo.snapshot()
	require.Empty(t, temp)
	require.Empty(t, stops)
	require.Zero(t, cache.burstCalls(), "burst must not touch Redis when disabled")
}

func TestOpenAICacheGuardBurstRuntime_PausesAtTenthWarmTurn(t *testing.T) {
	base := time.Date(2026, 12, 26, 13, 0, 0, 0, time.UTC)
	setOpenAICacheGuardClock(t, base)
	_, repo, rl := newOpenAICacheGuardBurstRuntime(t, openAICacheGuardBurstLiveConfig)

	// 首轮冷启动不计入，随后 9 轮 warm 异常也不触发。
	for i := 0; i < 10; i++ {
		feedOpenAICacheGuardBurst(rl, "s1", 17_000, 20_000)
	}
	temp, stops := repo.snapshot()
	require.Empty(t, temp, "cold turn + 9 warm turns must not pause")

	feedOpenAICacheGuardBurst(rl, "s1", 17_000, 20_000)
	temp, stops = repo.snapshot()
	require.Len(t, temp, 1, "the 10th consecutive warm bad turn must pause the account")
	require.Empty(t, stops, "burst must never hard stop")
	require.Equal(t, int64(1142), temp[0].id)
	require.WithinDuration(t, base.Add(30*time.Minute), temp[0].until, time.Second)
	require.Contains(t, temp[0].reason, "openai_cache_guard_burst:turns=10")
}

func TestOpenAICacheGuardBurstRuntime_GoodTurnResetsRun(t *testing.T) {
	setOpenAICacheGuardClock(t, time.Date(2026, 12, 26, 13, 0, 0, 0, time.UTC))
	_, repo, rl := newOpenAICacheGuardBurstRuntime(t, openAICacheGuardBurstLiveConfig)

	feedOpenAICacheGuardBurst(rl, "s1", 17_000, 20_000) // cold
	for i := 0; i < 9; i++ {
		feedOpenAICacheGuardBurst(rl, "s1", 17_000, 20_000)
	}
	feedOpenAICacheGuardBurst(rl, "s1", 200, 40_000) // healthy turn resets the run
	for i := 0; i < 9; i++ {
		feedOpenAICacheGuardBurst(rl, "s1", 17_000, 20_000)
	}
	temp, _ := repo.snapshot()
	require.Empty(t, temp, "a healthy turn must reset the consecutive counter")

	feedOpenAICacheGuardBurst(rl, "s1", 17_000, 20_000)
	temp, _ = repo.snapshot()
	require.Len(t, temp, 1)
}

func TestOpenAICacheGuardBurstRuntime_ZeroCacheAndSmallInputNeverPause(t *testing.T) {
	setOpenAICacheGuardClock(t, time.Date(2026, 12, 26, 13, 0, 0, 0, time.UTC))
	_, repo, rl := newOpenAICacheGuardBurstRuntime(t, openAICacheGuardBurstLiveConfig)

	for i := 0; i < 30; i++ {
		feedOpenAICacheGuardBurst(rl, "zero", 30_000, 0)     // 完全没缓存：正常
		feedOpenAICacheGuardBurst(rl, "small", 4_000, 4_000) // 未命中不足 8000
		feedOpenAICacheGuardBurst(rl, "high", 8_000, 40_000) // 单轮命中 83%
	}
	temp, stops := repo.snapshot()
	require.Empty(t, temp)
	require.Empty(t, stops)
}

func TestOpenAICacheGuardBurstRuntime_IdleGapResetsRun(t *testing.T) {
	base := time.Date(2026, 12, 26, 13, 0, 0, 0, time.UTC)
	setOpenAICacheGuardClock(t, base)
	_, repo, rl := newOpenAICacheGuardBurstRuntime(t, openAICacheGuardBurstLiveConfig)

	feedOpenAICacheGuardBurst(rl, "s1", 17_000, 20_000) // cold
	for i := 0; i < 9; i++ {
		feedOpenAICacheGuardBurst(rl, "s1", 17_000, 20_000)
	}
	// 空闲超过 idle_gap（600s）后的第一轮按冷启动处理，计数归零。
	setOpenAICacheGuardClock(t, base.Add(11*time.Minute))
	feedOpenAICacheGuardBurst(rl, "s1", 17_000, 20_000)
	for i := 0; i < 9; i++ {
		feedOpenAICacheGuardBurst(rl, "s1", 17_000, 20_000)
	}
	temp, _ := repo.snapshot()
	require.Empty(t, temp)
}

func TestOpenAICacheGuardBurstRuntime_NoDuplicatePauseWhilePaused(t *testing.T) {
	base := time.Date(2026, 12, 26, 13, 0, 0, 0, time.UTC)
	setOpenAICacheGuardClock(t, base)
	_, repo, rl := newOpenAICacheGuardBurstRuntime(t, openAICacheGuardBurstLiveConfig)

	for i := 0; i < 11; i++ {
		feedOpenAICacheGuardBurst(rl, "s1", 17_000, 20_000)
	}
	for i := 0; i < 11; i++ {
		feedOpenAICacheGuardBurst(rl, "s2", 17_000, 20_000)
	}
	temp, stops := repo.snapshot()
	require.Len(t, temp, 1, "a second session must not extend the pause while already paused")
	require.Empty(t, stops)
}

func TestOpenAICacheGuardBurstRuntime_LoopsAfterPauseExpires(t *testing.T) {
	base := time.Date(2026, 12, 26, 13, 0, 0, 0, time.UTC)
	setOpenAICacheGuardClock(t, base)
	_, repo, rl := newOpenAICacheGuardBurstRuntime(t, openAICacheGuardBurstLiveConfig)

	for i := 0; i < 11; i++ {
		feedOpenAICacheGuardBurst(rl, "s1", 17_000, 20_000)
	}
	temp, _ := repo.snapshot()
	require.Len(t, temp, 1)

	// 停调到点后按新流量重新计数：再连续 10 轮 warm 异常 → 再停 30 分钟。
	setOpenAICacheGuardClock(t, base.Add(31*time.Minute))
	feedOpenAICacheGuardBurst(rl, "s3", 17_000, 20_000) // cold
	for i := 0; i < 9; i++ {
		feedOpenAICacheGuardBurst(rl, "s3", 17_000, 20_000)
	}
	temp, _ = repo.snapshot()
	require.Len(t, temp, 1, "9 warm turns after recovery must not pause yet")
	feedOpenAICacheGuardBurst(rl, "s3", 17_000, 20_000)
	temp, stops := repo.snapshot()
	require.Len(t, temp, 2, "the loop must pause again after recovery")
	require.Empty(t, stops, "the loop must never hard stop")
	require.WithinDuration(t, base.Add(61*time.Minute), temp[1].until, time.Second)
}

func TestOpenAICacheGuardBurstRuntime_DryRunDoesNotPause(t *testing.T) {
	setOpenAICacheGuardClock(t, time.Date(2026, 12, 26, 13, 0, 0, 0, time.UTC))
	cache, repo, rl := newOpenAICacheGuardBurstRuntime(t, `{"enabled":true,"dry_run":true,"burst_enabled":true}`)
	for i := 0; i < 11; i++ {
		feedOpenAICacheGuardBurst(rl, "s1", 17_000, 20_000)
	}
	temp, stops := repo.snapshot()
	require.Empty(t, temp)
	require.Empty(t, stops)
	require.Equal(t, 11, cache.burstCalls(), "dry run still counts turns")
	require.Empty(t, cache.tempUnsched)
}

func TestOpenAICacheGuardBurstRuntime_MinAvailableAccounts(t *testing.T) {
	setOpenAICacheGuardClock(t, time.Date(2026, 12, 26, 13, 0, 0, 0, time.UTC))
	config := `{"enabled":true,"dry_run":true,"burst_enabled":true,"burst_dry_run":false,"burst_min_available_accounts":3}`

	t.Run("floor blocks the pause and allows a later retry", func(t *testing.T) {
		cache, repo, rl := newOpenAICacheGuardBurstRuntime(t, config)
		repo.available = 3 // 停调后只剩 2 个 < 3
		for i := 0; i < 11; i++ {
			feedOpenAICacheGuardBurst(rl, "s1", 17_000, 20_000)
		}
		temp, _ := repo.snapshot()
		require.Empty(t, temp)
		require.Empty(t, cache.paused, "a blocked pause must not leave the dedupe marker")

		repo.available = 4
		for i := 0; i < 10; i++ {
			feedOpenAICacheGuardBurst(rl, "s1", 17_000, 20_000)
		}
		temp, _ = repo.snapshot()
		require.Len(t, temp, 1, "the next 10 bad turns retry once the pool has room")
	})

	t.Run("enough accounts pauses", func(t *testing.T) {
		_, repo, rl := newOpenAICacheGuardBurstRuntime(t, config)
		repo.available = 4
		for i := 0; i < 11; i++ {
			feedOpenAICacheGuardBurst(rl, "s1", 17_000, 20_000)
		}
		temp, _ := repo.snapshot()
		require.Len(t, temp, 1)
	})
}

func TestOpenAICacheGuardBurstRuntime_WriteFailureReleasesMarker(t *testing.T) {
	setOpenAICacheGuardClock(t, time.Date(2026, 12, 26, 13, 0, 0, 0, time.UTC))
	cache, repo, rl := newOpenAICacheGuardBurstRuntime(t, openAICacheGuardBurstLiveConfig)
	repo.tempErr = errors.New("db down")
	for i := 0; i < 11; i++ {
		feedOpenAICacheGuardBurst(rl, "s1", 17_000, 20_000)
	}
	temp, _ := repo.snapshot()
	require.Empty(t, temp)
	require.Empty(t, cache.paused, "a failed DB write must release the dedupe marker")

	repo.tempErr = nil
	for i := 0; i < 10; i++ {
		feedOpenAICacheGuardBurst(rl, "s1", 17_000, 20_000)
	}
	temp, _ = repo.snapshot()
	require.Len(t, temp, 1)
}

// ---------------------------------------------------------------------------
// v2 硬停开关
// ---------------------------------------------------------------------------

const openAICacheGuardV2HardStopOffConfig = `{"enabled":true,"dry_run":false,"mode":"account_v2","account_hard_stop_enabled":false,"account_min_samples":10,"account_min_sessions":2}`

func TestOpenAICacheGuardV2_HardStopDisabledLoopsWithoutStopping(t *testing.T) {
	base := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	setOpenAICacheGuardClock(t, base)
	cache, repo, rl := newOpenAICacheGuardV2Runtime(t, openAICacheGuardV2HardStopOffConfig)

	// 2 个会话 × (1 冷 + 6 warm) 低命中 → 首次达标：临时停调 + 清空窗口。
	feedOpenAICacheGuardV2Samples(rl, "a", 2, 7, 10_000, 1_000)
	stops, temp := repo.snapshot()
	require.Empty(t, stops)
	require.Len(t, temp, 1)
	require.Equal(t, 1, cache.resets, "window must be reset after the temp unsched when hard stop is disabled")

	// 超过 confirm_seconds 后窗口再次达标：不硬停，只再做一次临时停调。
	setOpenAICacheGuardClock(t, base.Add(7*time.Hour))
	feedOpenAICacheGuardV2Samples(rl, "b", 2, 7, 10_000, 1_000)
	stops, temp = repo.snapshot()
	require.Empty(t, stops, "hard stop must stay disabled")
	require.Len(t, temp, 2, "a fresh bad window must trigger another temp unsched")
}

func TestOpenAICacheGuardV2_HardStopEnabledStillStops(t *testing.T) {
	base := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	setOpenAICacheGuardClock(t, base)
	_, repo, rl := newOpenAICacheGuardV2Runtime(t, `{"enabled":true,"dry_run":false,"mode":"account_v2","account_min_samples":10,"account_min_sessions":2}`)

	feedOpenAICacheGuardV2Samples(rl, "a", 2, 7, 10_000, 1_000)
	stops, temp := repo.snapshot()
	require.Empty(t, stops)
	require.Len(t, temp, 1)

	setOpenAICacheGuardClock(t, base.Add(7*time.Hour))
	feedOpenAICacheGuardV2Samples(rl, "b", 2, 7, 10_000, 1_000)
	stops, temp = repo.snapshot()
	require.Equal(t, []int64{1044}, stops, "default behaviour must still hard stop after the confirm window")
	require.Len(t, temp, 1)
}
