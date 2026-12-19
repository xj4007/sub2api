package service

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
)

type openAIPriorityAgeEntry struct {
	accountID int64
	boundAtMs int64
}

// openAIPriorityFullCacheStub 同时实现 config / KV / sticky age / stats 可选接口。
// TryLock 固定返回 false（测试不触发后台探测 goroutine）。
type openAIPriorityFullCacheStub struct {
	openAIPriorityConfigCacheStub

	mu          sync.Mutex
	ages        map[string]openAIPriorityAgeEntry
	kv          map[string]string
	stats       map[string]map[string]int64
	lockAllowed bool
}

func newOpenAIPriorityFullCacheStub(raw string) *openAIPriorityFullCacheStub {
	return &openAIPriorityFullCacheStub{
		openAIPriorityConfigCacheStub: openAIPriorityConfigCacheStub{raw: raw},
		ages:                          make(map[string]openAIPriorityAgeEntry),
		kv:                            make(map[string]string),
		stats:                         make(map[string]map[string]int64),
	}
}

func (c *openAIPriorityFullCacheStub) GetOpenAIPrioritySchedulerKV(_ context.Context, key string) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.kv[key], nil
}

func (c *openAIPriorityFullCacheStub) SetOpenAIPrioritySchedulerKV(_ context.Context, key, value string, _ int) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.kv[key] = value
	return nil
}

func (c *openAIPriorityFullCacheStub) TryLockOpenAIPrioritySchedulerKey(context.Context, string, int) (bool, error) {
	return c.lockAllowed, nil
}

func (c *openAIPriorityFullCacheStub) EnsureOpenAIPrioritySchedulerStickyAge(_ context.Context, key string, accountID int64, nowMs int64, _ int) (int64, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if cur, ok := c.ages[key]; ok && cur.accountID == accountID {
		return cur.boundAtMs, nil
	}
	c.ages[key] = openAIPriorityAgeEntry{accountID: accountID, boundAtMs: nowMs}
	return nowMs, nil
}

func (c *openAIPriorityFullCacheStub) IncrOpenAIPrioritySchedulerStats(_ context.Context, key string, fields map[string]int64, _ int) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.stats[key] == nil {
		c.stats[key] = make(map[string]int64)
	}
	for field, delta := range fields {
		c.stats[key][field] += delta
	}
	return nil
}

func (c *openAIPriorityFullCacheStub) seedAge(key string, accountID, boundAtMs int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ages[key] = openAIPriorityAgeEntry{accountID: accountID, boundAtMs: boundAtMs}
}

func (c *openAIPriorityFullCacheStub) seedHealth(key string, health openAIPriorityProbeHealth) {
	raw, _ := json.Marshal(health)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.kv[key] = string(raw)
}

func (c *openAIPriorityFullCacheStub) getHealth(key string) (openAIPriorityProbeHealth, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return parseOpenAIPriorityProbeHealth(c.kv[key])
}

func (c *openAIPriorityFullCacheStub) statsFor(key string) map[string]int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make(map[string]int64, len(c.stats[key]))
	for k, v := range c.stats[key] {
		out[k] = v
	}
	return out
}

func newPriorityV2TestService(
	accounts []Account,
	sessionBindings map[string]int64,
	concurrency schedulerTestConcurrencyCache,
	rawConfig string,
	cache *openAIPriorityFullCacheStub,
) *OpenAIGatewayService {
	resetOpenAIPrioritySchedulerConfigCacheForTest()
	if cache == nil {
		cache = newOpenAIPriorityFullCacheStub(rawConfig)
	}
	rl := newOpenAIAdvancedSchedulerRateLimitService("true", "true")
	rl.tempUnschedCache = cache
	cfg := &config.Config{}
	cfg.Gateway.OpenAIWS.LBTopK = 3
	cfg.Gateway.OpenAIWS.SchedulerScoreWeights.Priority = 1
	cfg.Gateway.OpenAIWS.SchedulerScoreWeights.Load = 1
	cfg.Gateway.OpenAIWS.SchedulerScoreWeights.SessionSticky = 3
	cfg.Gateway.Scheduling.StickySessionMaxWaiting = 2
	cfg.Gateway.Scheduling.FallbackWaitTimeout = 30 * time.Second
	cfg.Gateway.Scheduling.FallbackMaxWaiting = 10
	return &OpenAIGatewayService{
		accountRepo:        schedulerTestOpenAIAccountRepo{accounts: accounts},
		cache:              &schedulerTestGatewayCache{sessionBindings: sessionBindings},
		cfg:                cfg,
		rateLimitService:   rl,
		concurrencyService: NewConcurrencyService(concurrency),
	}
}

func TestParseOpenAIPrioritySchedulerConfigV2DefaultsAndClamp(t *testing.T) {
	cfg, err := parseOpenAIPrioritySchedulerConfig("")
	require.NoError(t, err)
	require.False(t, cfg.Enabled)
	require.Equal(t, 1800, cfg.StickyMaxAgeSeconds)
	require.Equal(t, 300, cfg.StickyJitterSeconds)
	require.True(t, cfg.StatsEnabled)
	require.True(t, cfg.Probe.Enabled)
	require.Equal(t, 10000, cfg.Probe.TTFTMs)
	require.Equal(t, 3, cfg.Probe.SuccessCount)
	require.Equal(t, 30, cfg.Probe.IntervalSeconds)
	require.Equal(t, 900, cfg.Probe.ValidSeconds)

	cfg, err = parseOpenAIPrioritySchedulerConfig(`{"enabled":true,"sticky_max_age_seconds":0,"probe":{"enabled":false}}`)
	require.NoError(t, err)
	require.Equal(t, 0, cfg.StickyMaxAgeSeconds)
	require.Equal(t, 0, cfg.StickyJitterSeconds)
	require.False(t, cfg.Probe.Enabled)

	cfg, err = parseOpenAIPrioritySchedulerConfig(`{"enabled":true,"sticky_max_age_seconds":10,"sticky_jitter_seconds":9999,"probe":{"ttft_ms":1,"success_count":0,"interval_seconds":1,"valid_seconds":99999}}`)
	require.NoError(t, err)
	require.Equal(t, 60, cfg.StickyMaxAgeSeconds)
	require.Equal(t, 30, cfg.StickyJitterSeconds)
	require.Equal(t, 1000, cfg.Probe.TTFTMs)
	require.Equal(t, 1, cfg.Probe.SuccessCount)
	require.Equal(t, 5, cfg.Probe.IntervalSeconds)
	require.Equal(t, 3600, cfg.Probe.ValidSeconds)

	cfg, err = parseOpenAIPrioritySchedulerConfig(`{"enabled":true,"sticky_max_age_seconds":900,"sticky_jitter_seconds":0,"stats_enabled":false}`)
	require.NoError(t, err)
	require.Equal(t, 900, cfg.StickyMaxAgeSeconds)
	require.Equal(t, 0, cfg.StickyJitterSeconds)
	require.False(t, cfg.StatsEnabled)
	require.True(t, cfg.Probe.Enabled)
}

func TestOpenAIPriorityProbeHealthFreshness(t *testing.T) {
	cfg := defaultOpenAIPrioritySchedulerConfig().Probe
	nowMs := int64(10_000_000)
	base := openAIPriorityProbeHealth{
		Status:            openAIPriorityProbeStatusHealthy,
		Successes:         3,
		StreakStartedAtMs: nowMs - 5000,
		LastProbeAtMs:     nowMs - 1000,
		LastSuccessAtMs:   nowMs - 1000,
		TTFTMs:            2500,
		ExpiresAtMs:       nowMs + 60_000,
	}
	require.True(t, openAIPriorityProbeFreshHealthy(base, cfg, nowMs))

	expired := base
	expired.ExpiresAtMs = nowMs
	require.False(t, openAIPriorityProbeFreshHealthy(expired, cfg, nowMs))

	warming := base
	warming.Status = openAIPriorityProbeStatusWarming
	require.False(t, openAIPriorityProbeFreshHealthy(warming, cfg, nowMs))

	tooSlow := base
	tooSlow.TTFTMs = cfg.TTFTMs + 1
	require.False(t, openAIPriorityProbeFreshHealthy(tooSlow, cfg, nowMs))

	tooFew := base
	tooFew.Successes = cfg.SuccessCount - 1
	require.False(t, openAIPriorityProbeFreshHealthy(tooFew, cfg, nowMs))

	raw, err := json.Marshal(base)
	require.NoError(t, err)
	parsed, ok := parseOpenAIPriorityProbeHealth(string(raw))
	require.True(t, ok)
	require.Equal(t, base, parsed)
	_, ok = parseOpenAIPriorityProbeHealth("{")
	require.False(t, ok)
}

func TestOpenAIPriorityStickyJitterOffset(t *testing.T) {
	first := openAIPriorityStickyJitterOffsetMs("session_jitter", 12, 1045, 300)
	second := openAIPriorityStickyJitterOffsetMs("session_jitter", 12, 1045, 300)
	require.Equal(t, first, second)
	require.GreaterOrEqual(t, first, int64(0))
	require.LessOrEqual(t, first, int64(300_000))
	require.Zero(t, openAIPriorityStickyJitterOffsetMs("session_jitter", 12, 1045, 0))
	other := openAIPriorityStickyJitterOffsetMs("session_jitter", 12, 1049, 300)
	require.NotEqual(t, first, other)
}

func TestOpenAIGatewayService_PriorityStickyMaxAgeRequiresHealthyProbe(t *testing.T) {
	t.Cleanup(resetOpenAIPrioritySchedulerConfigCacheForTest)
	ctx := context.Background()
	groupID := int64(102001)
	sessionHash := "priority_v2_sticky_session"
	const topID, stickyID = int64(53101), int64(53103)
	cfgRaw := `{"enabled":true,"sticky_max_age_seconds":1800,"sticky_jitter_seconds":0,"stats_enabled":true,"probe":{"enabled":true,"ttft_ms":10000,"success_count":3,"interval_seconds":30,"valid_seconds":900}}`

	build := func(seedAge bool, health *openAIPriorityProbeHealth) (*OpenAIGatewayService, *openAIPriorityFullCacheStub, []Account) {
		accounts := []Account{
			strictPriorityTestAccount(topID, 1, groupID),
			strictPriorityTestAccount(stickyID, 3, groupID),
		}
		cache := newOpenAIPriorityFullCacheStub(cfgRaw)
		if seedAge {
			cache.seedAge(openAIPriorityStickyAgeKey(groupID, sessionHash), stickyID, time.Now().Add(-31*time.Minute).UnixMilli())
		}
		if health != nil {
			cache.seedHealth(openAIPriorityProbeKey(topID, openAIPriorityModelToken("gpt-5.1")), *health)
		}
		svc := newPriorityV2TestService(accounts, map[string]int64{"openai:" + sessionHash: stickyID}, schedulerTestConcurrencyCache{}, cfgRaw, cache)
		return svc, cache, accounts
	}
	healthy := &openAIPriorityProbeHealth{
		Status:            openAIPriorityProbeStatusHealthy,
		Successes:         3,
		StreakStartedAtMs: time.Now().Add(-20 * time.Second).UnixMilli(),
		LastProbeAtMs:     time.Now().Add(-5 * time.Second).UnixMilli(),
		LastSuccessAtMs:   time.Now().Add(-5 * time.Second).UnixMilli(),
		TTFTMs:            2500,
		ExpiresAtMs:       time.Now().Add(10 * time.Minute).UnixMilli(),
	}

	t.Run("expired sticky with healthy probe migrates to top tier", func(t *testing.T) {
		svc, cache, _ := build(true, healthy)
		selection, decision, err := svc.SelectAccountWithScheduler(ctx, &groupID, "", sessionHash, "gpt-5.1", nil, OpenAIUpstreamTransportAny, false)
		require.NoError(t, err)
		require.NotNil(t, selection)
		require.Equal(t, topID, selection.Account.ID)
		require.Equal(t, openAIAccountScheduleLayerLoadBalance, decision.Layer)
		require.False(t, decision.StickySessionHit)
		statsKey := fmt.Sprintf("%s%d:%s:%s", openAIPrioritySchedulerStatsKeyPrefix, groupID, openAIPriorityModelToken("gpt-5.1"), time.Now().Format("20060102"))
		stats := cache.statsFor(statsKey)
		require.EqualValues(t, 1, stats["total"])
		require.EqualValues(t, 1, stats["req_session_hash"])
		require.EqualValues(t, 1, stats["layer_load_balance"])
		require.EqualValues(t, 1, stats[fmt.Sprintf("account_%d", topID)])
		require.Zero(t, stats["hit_session_sticky"])
		if selection.ReleaseFunc != nil {
			selection.ReleaseFunc()
		}
	})

	t.Run("expired sticky without probe health stays sticky", func(t *testing.T) {
		svc, _, _ := build(true, nil)
		selection, decision, err := svc.SelectAccountWithScheduler(ctx, &groupID, "", sessionHash, "gpt-5.1", nil, OpenAIUpstreamTransportAny, false)
		require.NoError(t, err)
		require.NotNil(t, selection)
		require.Equal(t, stickyID, selection.Account.ID)
		require.True(t, decision.StickySessionHit)
		if selection.ReleaseFunc != nil {
			selection.ReleaseFunc()
		}
	})

	t.Run("fresh sticky with healthy probe stays sticky", func(t *testing.T) {
		svc, _, _ := build(false, healthy)
		selection, decision, err := svc.SelectAccountWithScheduler(ctx, &groupID, "", sessionHash, "gpt-5.1", nil, OpenAIUpstreamTransportAny, false)
		require.NoError(t, err)
		require.NotNil(t, selection)
		require.Equal(t, stickyID, selection.Account.ID)
		require.True(t, decision.StickySessionHit)
		if selection.ReleaseFunc != nil {
			selection.ReleaseFunc()
		}
	})

	t.Run("expired sticky with expired probe health stays sticky", func(t *testing.T) {
		expired := *healthy
		expired.ExpiresAtMs = time.Now().Add(-time.Second).UnixMilli()
		svc, _, _ := build(true, &expired)
		selection, _, err := svc.SelectAccountWithScheduler(ctx, &groupID, "", sessionHash, "gpt-5.1", nil, OpenAIUpstreamTransportAny, false)
		require.NoError(t, err)
		require.NotNil(t, selection)
		require.Equal(t, stickyID, selection.Account.ID)
		if selection.ReleaseFunc != nil {
			selection.ReleaseFunc()
		}
	})
}

func TestFilterOpenAIStrictPriorityTier_PreviousResponseHardPinNotAged(t *testing.T) {
	t.Cleanup(resetOpenAIPrioritySchedulerConfigCacheForTest)
	ctx := context.Background()
	groupID := int64(102002)
	sessionHash := "priority_v2_prev_response"
	const topID, stickyID = int64(53201), int64(53203)
	accounts := []Account{
		strictPriorityTestAccount(topID, 1, groupID),
		strictPriorityTestAccount(stickyID, 3, groupID),
	}
	cfgRaw := `{"enabled":true,"sticky_max_age_seconds":1800,"sticky_jitter_seconds":0,"probe":{"enabled":true,"ttft_ms":10000,"success_count":3,"interval_seconds":30,"valid_seconds":900}}`
	cache := newOpenAIPriorityFullCacheStub(cfgRaw)
	cache.seedAge(openAIPriorityStickyAgeKey(groupID, sessionHash), stickyID, time.Now().Add(-31*time.Minute).UnixMilli())
	cache.seedHealth(openAIPriorityProbeKey(topID, openAIPriorityModelToken("gpt-5.1")), openAIPriorityProbeHealth{
		Status:          openAIPriorityProbeStatusHealthy,
		Successes:       3,
		LastProbeAtMs:   time.Now().Add(-5 * time.Second).UnixMilli(),
		LastSuccessAtMs: time.Now().Add(-5 * time.Second).UnixMilli(),
		TTFTMs:          2500,
		ExpiresAtMs:     time.Now().Add(10 * time.Minute).UnixMilli(),
	})
	svc := newPriorityV2TestService(accounts, nil, schedulerTestConcurrencyCache{}, cfgRaw, cache)
	req := OpenAIAccountScheduleRequest{
		GroupID:                 &groupID,
		Platform:                PlatformOpenAI,
		SessionHash:             sessionHash,
		StickyAccountID:         stickyID,
		StickyWeighted:          true,
		PreviousResponseID:      "resp_hard_pin",
		PreviousResponseCanMove: false,
		RequestedModel:          "gpt-5.1",
	}
	filtered, migrated := svc.filterOpenAIStrictPriorityTier(ctx, req, []*Account{&accounts[0], &accounts[1]})
	require.False(t, migrated)
	require.Len(t, filtered, 1)
	require.Equal(t, stickyID, filtered[0].ID, "hard previous_response_id must keep the original sticky account even after 30 minutes")

	req.PreviousResponseID = ""
	req.SessionHash = sessionHash
	filtered, migrated = svc.filterOpenAIStrictPriorityTier(ctx, req, []*Account{&accounts[0], &accounts[1]})
	require.True(t, migrated)
	require.Len(t, filtered, 1)
	require.Equal(t, topID, filtered[0].ID)
}

func TestOpenAIGatewayService_PriorityStatsLayers(t *testing.T) {
	t.Cleanup(resetOpenAIPrioritySchedulerConfigCacheForTest)
	ctx := context.Background()
	groupID := int64(102003)
	cfgRaw := `{"enabled":true,"stats_enabled":true}`
	cache := newOpenAIPriorityFullCacheStub(cfgRaw)
	svc := newPriorityV2TestService(nil, nil, schedulerTestConcurrencyCache{}, cfgRaw, cache)
	req := OpenAIAccountScheduleRequest{
		GroupID:            &groupID,
		Platform:           PlatformOpenAI,
		PreviousResponseID: "resp_stats",
		SessionHash:        "session_stats",
		RequestedModel:     "gpt-5.1",
	}
	decision := OpenAIAccountScheduleDecision{
		Layer:             openAIAccountScheduleLayerPreviousResponse,
		StickyPreviousHit: true,
		SelectedAccountID: 12345,
	}
	svc.recordOpenAIPrioritySchedulerStats(ctx, req, decision)
	key := fmt.Sprintf("%s%d:%s:%s", openAIPrioritySchedulerStatsKeyPrefix, groupID, openAIPriorityModelToken("gpt-5.1"), time.Now().Format("20060102"))
	stats := cache.statsFor(key)
	require.EqualValues(t, 1, stats["total"])
	require.EqualValues(t, 1, stats["req_previous_response"])
	require.EqualValues(t, 1, stats["req_session_hash"])
	require.EqualValues(t, 1, stats["req_previous_response_and_session"])
	require.EqualValues(t, 1, stats["layer_previous_response"])
	require.EqualValues(t, 1, stats["hit_previous_response"])
	require.EqualValues(t, 1, stats["hit_sticky_any"])
	require.EqualValues(t, 1, stats["account_12345"])
	require.Zero(t, stats["hit_session_sticky"])
}
