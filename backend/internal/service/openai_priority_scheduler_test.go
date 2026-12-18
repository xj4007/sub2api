package service

import (
	"context"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
)

type openAIPriorityConfigCacheStub struct {
	raw string
}

func (c *openAIPriorityConfigCacheStub) SetTempUnsched(context.Context, int64, *TempUnschedState) error {
	return nil
}

func (c *openAIPriorityConfigCacheStub) GetTempUnsched(context.Context, int64) (*TempUnschedState, error) {
	return nil, nil
}

func (c *openAIPriorityConfigCacheStub) DeleteTempUnsched(context.Context, int64) error {
	return nil
}

func (c *openAIPriorityConfigCacheStub) GetOpenAIPrioritySchedulerConfig(context.Context) (string, error) {
	return c.raw, nil
}

func newStrictPriorityTestService(
	accounts []Account,
	sessionBindings map[string]int64,
	concurrency schedulerTestConcurrencyCache,
	enabled bool,
) *OpenAIGatewayService {
	resetOpenAIPrioritySchedulerConfigCacheForTest()
	raw := `{"enabled":false}`
	if enabled {
		raw = `{"enabled":true}`
	}
	rl := newOpenAIAdvancedSchedulerRateLimitService("true", "true")
	rl.tempUnschedCache = &openAIPriorityConfigCacheStub{raw: raw}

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

func strictPriorityTestAccount(id int64, priority int, groupID int64) Account {
	return Account{
		ID:          id,
		Platform:    PlatformOpenAI,
		Type:        AccountTypeAPIKey,
		Status:      StatusActive,
		Schedulable: true,
		Concurrency: 1,
		Priority:    priority,
		GroupIDs:    []int64{groupID},
	}
}

func TestParseOpenAIPrioritySchedulerConfig(t *testing.T) {
	cfg, err := parseOpenAIPrioritySchedulerConfig("")
	require.NoError(t, err)
	require.False(t, cfg.Enabled)

	cfg, err = parseOpenAIPrioritySchedulerConfig("{}")
	require.NoError(t, err)
	require.False(t, cfg.Enabled)

	cfg, err = parseOpenAIPrioritySchedulerConfig(`{"enabled":false}`)
	require.NoError(t, err)
	require.False(t, cfg.Enabled)

	cfg, err = parseOpenAIPrioritySchedulerConfig(`{"enabled":true}`)
	require.NoError(t, err)
	require.True(t, cfg.Enabled)

	_, err = parseOpenAIPrioritySchedulerConfig(`{"enabled":`)
	require.Error(t, err)
}

func TestOpenAIStrictPriorityScope(t *testing.T) {
	resetOpenAIPrioritySchedulerConfigCacheForTest()
	t.Cleanup(resetOpenAIPrioritySchedulerConfigCacheForTest)

	rl := newOpenAIAdvancedSchedulerRateLimitService("true", "true")
	rl.tempUnschedCache = &openAIPriorityConfigCacheStub{raw: `{"enabled":true}`}
	svc := &OpenAIGatewayService{rateLimitService: rl}

	require.True(t, svc.openAIStrictPrioritySchedulingActive(context.Background(), OpenAIAccountScheduleRequest{Platform: PlatformOpenAI}))
	require.False(t, svc.openAIStrictPrioritySchedulingActive(context.Background(), OpenAIAccountScheduleRequest{Platform: PlatformGrok}))
	require.False(t, svc.openAIStrictPrioritySchedulingActive(context.Background(), OpenAIAccountScheduleRequest{Platform: PlatformAnthropic}))
}

func TestOpenAIGatewayService_StrictPrioritySelectsHighestTier(t *testing.T) {
	t.Cleanup(resetOpenAIPrioritySchedulerConfigCacheForTest)
	ctx := context.Background()
	groupID := int64(101801)
	accounts := []Account{
		strictPriorityTestAccount(51803, 3, groupID),
		strictPriorityTestAccount(51801, 1, groupID),
		strictPriorityTestAccount(51802, 2, groupID),
	}
	svc := newStrictPriorityTestService(accounts, nil, schedulerTestConcurrencyCache{}, true)

	selection, decision, err := svc.SelectAccountWithScheduler(ctx, &groupID, "", "strict_priority_session", "gpt-5.1", nil, OpenAIUpstreamTransportAny, false)
	require.NoError(t, err)
	require.NotNil(t, selection)
	require.NotNil(t, selection.Account)
	require.Equal(t, int64(51801), selection.Account.ID)
	require.Equal(t, openAIAccountScheduleLayerLoadBalance, decision.Layer)
	if selection.ReleaseFunc != nil {
		selection.ReleaseFunc()
	}
}

func TestOpenAIGatewayService_StrictPriorityPreservesLowerTierSticky(t *testing.T) {
	t.Cleanup(resetOpenAIPrioritySchedulerConfigCacheForTest)
	ctx := context.Background()
	groupID := int64(101802)
	accounts := []Account{
		strictPriorityTestAccount(51901, 1, groupID),
		strictPriorityTestAccount(51903, 3, groupID),
	}
	bindings := map[string]int64{"openai:strict_priority_sticky_session": 51903}

	disabled := newStrictPriorityTestService(accounts, bindings, schedulerTestConcurrencyCache{}, false)
	selection, _, err := disabled.SelectAccountWithScheduler(ctx, &groupID, "", "strict_priority_sticky_session", "gpt-5.1", nil, OpenAIUpstreamTransportAny, false)
	require.NoError(t, err)
	require.NotNil(t, selection)
	require.Equal(t, int64(51903), selection.Account.ID, "without strict mode the existing sticky behavior is unchanged")
	if selection.ReleaseFunc != nil {
		selection.ReleaseFunc()
	}

	enabled := newStrictPriorityTestService(accounts, bindings, schedulerTestConcurrencyCache{}, true)
	selection, _, err = enabled.SelectAccountWithScheduler(ctx, &groupID, "", "strict_priority_sticky_session", "gpt-5.1", nil, OpenAIUpstreamTransportAny, false)
	require.NoError(t, err)
	require.NotNil(t, selection)
	require.Equal(t, int64(51903), selection.Account.ID, "strict priority preserves a healthy lower-priority sticky binding")
	if selection.ReleaseFunc != nil {
		selection.ReleaseFunc()
	}
}

func TestOpenAIGatewayService_StrictPriorityPreservesLowerTierStickyWhenStickyWeightedDisabled(t *testing.T) {
	t.Cleanup(resetOpenAIPrioritySchedulerConfigCacheForTest)
	ctx := context.Background()
	groupID := int64(101805)
	accounts := []Account{
		strictPriorityTestAccount(52201, 1, groupID),
		strictPriorityTestAccount(52203, 3, groupID),
	}
	resetOpenAIPrioritySchedulerConfigCacheForTest()
	rl := newOpenAIAdvancedSchedulerRateLimitService("true")
	rl.tempUnschedCache = &openAIPriorityConfigCacheStub{raw: `{"enabled":true}`}
	cfg := &config.Config{}
	cfg.Gateway.OpenAIWS.LBTopK = 3
	cfg.Gateway.OpenAIWS.SchedulerScoreWeights.Priority = 1
	cfg.Gateway.OpenAIWS.SchedulerScoreWeights.Load = 1
	cfg.Gateway.OpenAIWS.SchedulerScoreWeights.SessionSticky = 3
	bindings := map[string]int64{"openai:strict_priority_non_weighted_sticky": 52203}
	svc := &OpenAIGatewayService{
		accountRepo:        schedulerTestOpenAIAccountRepo{accounts: accounts},
		cache:              &schedulerTestGatewayCache{sessionBindings: bindings},
		cfg:                cfg,
		rateLimitService:   rl,
		concurrencyService: NewConcurrencyService(schedulerTestConcurrencyCache{}),
	}

	selection, decision, err := svc.SelectAccountWithScheduler(ctx, &groupID, "", "strict_priority_non_weighted_sticky", "gpt-5.1", nil, OpenAIUpstreamTransportAny, false)
	require.NoError(t, err)
	require.NotNil(t, selection)
	require.Equal(t, int64(52203), selection.Account.ID, "strict mode preserves the non-weighted session-sticky account too")
	require.Equal(t, openAIAccountScheduleLayerSessionSticky, decision.Layer)
	if selection.ReleaseFunc != nil {
		selection.ReleaseFunc()
	}
}

func TestOpenAIGatewayService_StrictPrioritySkipsModelRateLimitedTopTier(t *testing.T) {
	t.Cleanup(resetOpenAIPrioritySchedulerConfigCacheForTest)
	ctx := context.Background()
	groupID := int64(101803)
	top := strictPriorityTestAccount(52001, 1, groupID)
	top.Extra = map[string]any{
		"model_rate_limits": map[string]any{
			"gpt-5.1": map[string]any{
				"rate_limit_reset_at": time.Now().Add(15 * time.Minute).UTC().Format(time.RFC3339),
			},
		},
	}
	next := strictPriorityTestAccount(52002, 2, groupID)
	svc := newStrictPriorityTestService([]Account{top, next}, nil, schedulerTestConcurrencyCache{}, true)

	selection, _, err := svc.SelectAccountWithScheduler(ctx, &groupID, "", "strict_priority_limited", "gpt-5.1", nil, OpenAIUpstreamTransportAny, false)
	require.NoError(t, err)
	require.NotNil(t, selection)
	require.Equal(t, int64(52002), selection.Account.ID, "a model-rate-limited top tier should fall through to the next priority tier")
	if selection.ReleaseFunc != nil {
		selection.ReleaseFunc()
	}
}

func TestOpenAIGatewayService_StrictPriorityWaitsForBusyTopTier(t *testing.T) {
	t.Cleanup(resetOpenAIPrioritySchedulerConfigCacheForTest)
	ctx := context.Background()
	groupID := int64(101804)
	accounts := []Account{
		strictPriorityTestAccount(52101, 1, groupID),
		strictPriorityTestAccount(52102, 2, groupID),
	}
	concurrency := schedulerTestConcurrencyCache{
		acquireResults: map[int64]bool{
			52101: false,
			52102: true,
		},
		waitCounts: map[int64]int{52101: 0},
		loadMap: map[int64]*AccountLoadInfo{
			52101: {AccountID: 52101, LoadRate: 90, WaitingCount: 9},
			52102: {AccountID: 52102, LoadRate: 1, WaitingCount: 0},
		},
	}
	svc := newStrictPriorityTestService(accounts, nil, concurrency, true)

	selection, decision, err := svc.SelectAccountWithScheduler(ctx, &groupID, "", "strict_priority_busy", "gpt-5.1", nil, OpenAIUpstreamTransportAny, false)
	require.NoError(t, err)
	require.NotNil(t, selection)
	require.NotNil(t, selection.Account)
	require.Equal(t, int64(52101), selection.Account.ID, "busy top tier must wait instead of spilling to a lower priority")
	require.False(t, selection.Acquired)
	require.NotNil(t, selection.WaitPlan)
	require.Equal(t, int64(52101), selection.WaitPlan.AccountID)
	require.Equal(t, openAIAccountScheduleLayerLoadBalance, decision.Layer)
	if selection.ReleaseFunc != nil {
		selection.ReleaseFunc()
	}
}
