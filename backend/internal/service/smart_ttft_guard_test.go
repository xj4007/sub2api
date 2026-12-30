package service

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type smartTTFTTestCache struct {
	values map[string]string
	reads  int
	config string
}

func (c *smartTTFTTestCache) SetTempUnsched(context.Context, int64, *TempUnschedState) error {
	return nil
}
func (c *smartTTFTTestCache) GetTempUnsched(context.Context, int64) (*TempUnschedState, error) {
	return nil, nil
}
func (c *smartTTFTTestCache) DeleteTempUnsched(context.Context, int64) error { return nil }
func (c *smartTTFTTestCache) GetSmartTTFTConfig(context.Context) (string, error) {
	return c.config, nil
}
func (c *smartTTFTTestCache) ReadSmartTTFT(_ context.Context, keys []string) (map[string]string, error) {
	c.reads++
	out := map[string]string{}
	for _, key := range keys {
		if v, ok := c.values[key]; ok {
			out[key] = v
		}
	}
	return out, nil
}
func (c *smartTTFTTestCache) UpdateSmartTTFT(_ context.Context, keys []string, change func(map[string]string) (map[string]string, error), _ time.Duration) error {
	cur := map[string]string{}
	for _, key := range keys {
		if v, ok := c.values[key]; ok {
			cur[key] = v
		}
	}
	updates, err := change(cur)
	if err != nil {
		return err
	}
	if c.values == nil {
		c.values = map[string]string{}
	}
	for key, value := range updates {
		c.values[key] = value
	}
	return nil
}

func smartTTFTTestService(cache *smartTTFTTestCache) *OpenAIGatewayService {
	return &OpenAIGatewayService{rateLimitService: &RateLimitService{tempUnschedCache: cache}}
}

func smartTTFTTestAccount(id int64, platform, baseURL string, priority int) *Account {
	return &Account{
		ID: id, Platform: platform, Type: AccountTypeAPIKey, Status: StatusActive,
		Schedulable: true, Concurrency: 1, Priority: priority,
		GroupIDs:    []int64{21},
		Credentials: map[string]any{"base_url": baseURL, "api_protocol": APIProtocolChatCompletions},
	}
}

func newSmartTTFTTestRequest(cfg smartTTFTConfig, group int64, account *Account) *smartTTFTRequest {
	t := &smartTTFTRequest{
		cfg: cfg, group: group, platform: account.Platform, model: "deepseek-flash",
		inbound: APIProtocolChatCompletions, bodyBytes: 1000, bucket: 0,
		event: "event-1", user: "user-a", session: "session-a",
	}
	t.scope = smartTTFTPrefix + smartToken(t.group, t.platform, t.model, t.inbound, cfg.DryRun, cfg.Channel, cfg.Probe, cfg.StrictDS, cfg.Epoch) + ":"
	return t
}

func TestParseSmartTTFTConfig(t *testing.T) {
	cfg, err := parseSmartTTFTConfig("")
	require.NoError(t, err)
	require.False(t, cfg.Enabled)
	require.True(t, cfg.DryRun)
	require.Equal(t, 100, cfg.ProbeDailyLimit)

	cfg, err = parseSmartTTFTConfig(`{"enabled":true,"dry_run":false,"groups":[21],"channel_enabled":true,"deepseek_strict_priority":true,"probe_enabled":true,"probe_daily_limit":10}`)
	require.NoError(t, err)
	require.True(t, cfg.Enabled)
	require.False(t, cfg.DryRun)
	require.Equal(t, []int64{21}, cfg.Groups)

	_, err = parseSmartTTFTConfig(`{"enabled":true}`)
	require.Error(t, err)
	_, err = parseSmartTTFTConfig(`{"enabled":true,"groups":[0]}`)
	require.Error(t, err)
	_, err = parseSmartTTFTConfig(`{"enabled":true,"groups":[21],"unknown":true}`)
	require.Error(t, err)
}

func TestSmartTTFTWindowDeduplicatesFiltersAndRejectsParallelBurst(t *testing.T) {
	now := int64(1_700_000_000_000)
	var w smartWindow
	for i := range 3 {
		require.True(t, w.add(smartSample{ID: string(rune('a' + i)), At: now + int64(i)*1000, Start: now, MS: 100, Slow: true}, 60000, 32))
	}
	// A batch that all started before the first failure completed is one outage,
	// not three sequential failures.
	d := w.evidence()
	require.Equal(t, 3, d.slow)
	require.False(t, d.repeated)
	require.False(t, d.sequentialSevere)

	// The same request ID cannot inflate evidence after a retry/replay.
	require.False(t, w.add(smartSample{ID: "a", At: now + 5000, Start: now + 4000, MS: 100, Slow: true}, 60000, 32))
	require.Equal(t, 3, len(w))
	require.True(t, w.add(smartSample{ID: "later", At: now + 50000, Start: now + 50000, MS: 100, Slow: true}, 60000, 32))
	require.True(t, w.evidence().repeated)
	require.True(t, w.add(smartSample{ID: "expired", At: now + 50000 + 60001, Start: now + 50000 + 60001, MS: 100, Slow: true}, 60000, 32))
}

func TestSmartTTFTWindowSevereRequiresSequentialEvidence(t *testing.T) {
	now := int64(1_700_000_000_000)
	var w smartWindow
	// Two requests started together but completed far apart are still one burst.
	require.True(t, w.add(smartSample{ID: "a", At: now + 1000, Start: now, MS: 1000}, 600000, 32))
	require.True(t, w.add(smartSample{ID: "b", At: now + 70000, Start: now + 10000, MS: 60001, Slow: true}, 600000, 32))
	require.False(t, w.evidence().sequentialSevere)
	require.True(t, w.add(smartSample{ID: "c", At: now + 140000, Start: now + 100000, MS: 60001, Slow: true}, 600000, 32))
	require.True(t, w.evidence().sequentialSevere)
}

func TestSmartTTFTChannelPauseNeedsMultipleUsersAndRatio(t *testing.T) {
	now := int64(1_700_000_000_000)
	var w smartWindow
	for i, user := range []string{"a", "b", "a"} {
		_ = w.add(smartSample{ID: string(rune('a' + i)), At: now + int64(i*70000) + 60001, Start: now + int64(i*70000), MS: 60001, Slow: true, User: user}, smartChannelWindow, 32)
	}
	band := smartBand{}
	_, paused := band.observe(w)
	require.True(t, paused)
	require.Greater(t, band.PauseUntil, now)
	var h smartHealth
	require.False(t, h.paused(0, now))
	h.Bands[0] = band
	require.True(t, h.paused(0, now))
	// A pause in one band does not block a different length bucket on its own.
	require.False(t, h.paused(1, now))
	h.Bands[1].PauseUntil = now + 100
	require.True(t, h.paused(1, now))
}

func TestSmartTTFTSessionAvoidsAndBindsOnlyThisSession(t *testing.T) {
	now := int64(1_700_000_000_000)
	cfg := smartTTFTConfig{Enabled: true, DryRun: false, Groups: []int64{21}, Channel: true}
	acct := smartTTFTTestAccount(101, PlatformDeepseek, "https://relay.example.com/v1", 1)
	sr := newSmartTTFTTestRequest(cfg, 21, acct)
	route, protocol := sr.route(acct, sr.model)
	require.NotEmpty(t, route)
	require.Equal(t, APIProtocolChatCompletions, protocol)

	cache := &smartTTFTTestCache{}
	for i := range 3 {
		start := now + int64(i*70000)
		x := smartSample{ID: sr.event + string(rune('0'+i)), User: "user-a", Session: "session-a", Start: start, At: start + 60001, MS: 60001}
		require.NoError(t, sr.record(context.Background(), cache, route, acct.ID, 1000, x))
	}
	var st smartSessionState
	require.NoError(t, smartDecode(cache.values[sr.sessionKey()], &st))
	require.Equal(t, route, st.Avoid)
	require.Greater(t, st.Until, now)
}

func TestSmartTTFTSelectionFiltersSessionAndFallsBackWithoutCapacity(t *testing.T) {
	now := time.Now().UnixMilli()
	cfg := smartTTFTConfig{Enabled: true, DryRun: false, Groups: []int64{21}, Channel: true}
	svc := smartTTFTTestService(&smartTTFTTestCache{})
	one := smartTTFTTestAccount(1, PlatformDeepseek, "https://one.example.com/v1", 1)
	two := smartTTFTTestAccount(2, PlatformDeepseek, "https://two.example.com/v1", 2)
	sr := newSmartTTFTTestRequest(cfg, 21, one)
	r1, _ := sr.route(one, sr.model)
	r2, _ := sr.route(two, sr.model)
	cache := &smartTTFTTestCache{values: map[string]string{
		sr.sessionKey():      smartJSON(smartSessionState{Avoid: r1, Until: now + 60000}),
		sr.scope + "h:" + r1: smartJSON(smartHealth{}),
		sr.scope + "h:" + r2: smartJSON(smartHealth{}),
	}}
	svc.rateLimitService.tempUnschedCache = cache
	ctx := context.WithValue(context.Background(), smartTTFTContextKey{}, sr)
	req := OpenAIAccountScheduleRequest{GroupID: &sr.group, Platform: PlatformDeepseek, RequestedModel: sr.model, StickyAccountID: one.ID}
	got := svc.applySmartTTFTSelection(ctx, &req, []*Account{one, two})
	require.Len(t, got, 1)
	require.Equal(t, two.ID, got[0].ID)
	require.Zero(t, req.StickyAccountID)

	// If the other account is unavailable, keep the original candidate rather
	// than converting a soft avoidance into an outage.
	req.StickyAccountID = one.ID
	got = svc.applySmartTTFTSelection(ctx, &req, []*Account{one})
	require.Len(t, got, 1)
	require.Equal(t, one.ID, got[0].ID)
}

func TestSmartTTFTSelectionIgnoresOfficialDeepseek(t *testing.T) {
	official := smartTTFTTestAccount(1, PlatformDeepseek, "https://api.deepseek.com/v1", 1)
	require.True(t, isOfficialDeepseekAccount(official))
	third := smartTTFTTestAccount(2, PlatformDeepseek, "https://relay.example.com/v1", 2)
	require.False(t, isOfficialDeepseekAccount(third))
	svc := smartTTFTTestService(&smartTTFTTestCache{})
	req := OpenAIAccountScheduleRequest{GroupID: smartTTFTPtrInt64(21), Platform: PlatformDeepseek, RequestedModel: "deepseek-flash", StickyWeighted: true}
	got, migrated := svc.filterSmartDeepseekStrictPriorityTier(context.Background(), req, []*Account{third, official})
	require.False(t, migrated)
	require.Len(t, got, 2)
	// Pure third-party candidates choose the highest-priority tier.
	req.StickyWeighted = false
	got, _ = svc.filterSmartDeepseekStrictPriorityTier(context.Background(), req, []*Account{
		smartTTFTTestAccount(3, PlatformDeepseek, "https://three.example.com/v1", 2),
		smartTTFTTestAccount(4, PlatformDeepseek, "https://four.example.com/v1", 1),
	})
	require.Len(t, got, 1)
	require.Equal(t, int64(4), got[0].ID)
}

func smartTTFTPtrInt64(v int64) *int64 { return &v }

func TestSmartTTFTChannelPauseNeedsNonHighEvidenceAndCapacityFloor(t *testing.T) {
	now := time.Now().UnixMilli()
	cfg := smartTTFTConfig{Enabled: true, DryRun: false, Groups: []int64{21}, Channel: true}
	svc := smartTTFTTestService(&smartTTFTTestCache{})
	one := smartTTFTTestAccount(1, PlatformDeepseek, "https://one.example.com/v1", 1)
	two := smartTTFTTestAccount(2, PlatformDeepseek, "https://two.example.com/v1", 2)
	sr := newSmartTTFTTestRequest(cfg, 21, one)
	r1, _ := sr.route(one, sr.model)
	r2, _ := sr.route(two, sr.model)
	// All slow samples are high-reasoning: no channel pause.
	var w smartWindow
	for i, user := range []string{"a", "b", "a"} {
		start := now + int64(i*70000)
		_ = w.add(smartSample{ID: string(rune('h' + i)), At: start + 60001, Start: start, MS: 60001, Slow: true, High: true, User: user}, smartChannelWindow, 32)
	}
	var allHighBand smartBand
	_, paused := allHighBand.observe(w)
	require.False(t, paused)
	// One paused route with two candidates does not remove the last capacity.
	pausedHealth := smartJSON(smartHealth{Bands: [3]smartBand{{PauseUntil: now + 60000}}})
	cache := &smartTTFTTestCache{values: map[string]string{
		sr.sessionKey():      smartJSON(smartSessionState{}),
		sr.scope + "h:" + r1: pausedHealth,
		sr.scope + "h:" + r2: smartJSON(smartHealth{}),
	}}
	svc.rateLimitService.tempUnschedCache = cache
	req := OpenAIAccountScheduleRequest{GroupID: &sr.group, Platform: PlatformDeepseek, RequestedModel: sr.model}
	ctx := context.WithValue(context.Background(), smartTTFTContextKey{}, sr)
	got := svc.applySmartTTFTSelection(ctx, &req, []*Account{one, two})
	require.Len(t, got, 2)
	// With three candidates there are still two after removing one paused route.
	three := smartTTFTTestAccount(3, PlatformDeepseek, "https://three.example.com/v1", 3)
	r3, _ := sr.route(three, sr.model)
	cache.values[sr.scope+"h:"+r3] = smartJSON(smartHealth{})
	got = svc.applySmartTTFTSelection(ctx, &req, []*Account{one, two, three})
	require.Len(t, got, 2)
}

func TestWithSmartTTFTContextAndStrongBindings(t *testing.T) {
	resetOpenAIAdvancedSchedulerSettingCacheForTest()
	t.Cleanup(resetOpenAIAdvancedSchedulerSettingCacheForTest)
	cache := &smartTTFTTestCache{config: `{"enabled":true,"dry_run":false,"groups":[21],"channel_enabled":true}`}
	rl := newOpenAIAdvancedSchedulerRateLimitService("true", "true")
	rl.tempUnschedCache = cache
	svc := &OpenAIGatewayService{rateLimitService: rl}
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest("POST", "/v1/chat/completions", nil)
	c.Request.Header.Set("session-id", "session-x")
	groupID := int64(21)
	key := &APIKey{ID: 7, UserID: 9, GroupID: &groupID, Group: &Group{ID: groupID, Platform: PlatformDeepseek}}
	body := []byte(`{"model":"deepseek-flash","messages":[{"role":"user","content":"hi"}]}`)
	ctx := svc.WithSmartTTFT(context.Background(), c, key, "session-hash", "deepseek-flash", APIProtocolChatCompletions, body, true)
	sr := smartRequest(ctx)
	require.NotNil(t, sr)
	require.False(t, sr.weak)
	require.NotEmpty(t, sr.session)

	strong := []byte(`{"model":"deepseek-flash","previous_response_id":"resp_1","messages":[{"role":"user","content":"hi"}]}`)
	require.Nil(t, smartRequest(svc.WithSmartTTFT(context.Background(), c, key, "session-hash", "deepseek-flash", APIProtocolChatCompletions, strong, true)))
	compressed := []byte(`{"model":"deepseek-flash","input":[{"role":"user","content":"hi"},{"type":"compaction_trigger"}]}`)
	require.Nil(t, smartRequest(svc.WithSmartTTFT(context.Background(), c, key, "session-hash", "deepseek-flash", APIProtocolResponses, compressed, true)))
	require.Nil(t, smartRequest(svc.WithSmartTTFT(context.Background(), c, key, "session-hash", "deepseek-flash", APIProtocolChatCompletions, body, false)))
}

func TestSmartTTFTBaseURLRejectsOfficialDeepseekButAcceptsRelay(t *testing.T) {
	official := smartTTFTTestAccount(1, PlatformDeepseek, "https://api.deepseek.com/v1", 1)
	_, ok := smartTTFTBaseURL(official, APIProtocolChatCompletions)
	require.False(t, ok)
	relay := smartTTFTTestAccount(2, PlatformDeepseek, "https://relay.example.com/v1", 1)
	_, ok = smartTTFTBaseURL(relay, APIProtocolChatCompletions)
	require.True(t, ok)
	missing := smartTTFTTestAccount(3, PlatformOpenAI, "", 1)
	_, ok = smartTTFTBaseURL(missing, APIProtocolChatCompletions)
	require.False(t, ok)
}

func TestSmartTTFTProbeRejectsUnsupportedTargets(t *testing.T) {
	svc := &OpenAIGatewayService{}
	_, err := svc.executeSmartTTFTProbe(context.Background(), smartTTFTTestAccount(1, PlatformDeepseek, "https://relay.example.com/v1", 1), "deepseek-flash", APIProtocolAnthropic)
	require.Error(t, err)
	svc2 := &OpenAIGatewayService{}
	// The check must happen before any network client is touched.
	_, err = svc2.executeSmartTTFTProbe(context.Background(), smartTTFTTestAccount(1, PlatformDeepseek, "https://api.deepseek.com/v1", 1), "deepseek-flash", APIProtocolChatCompletions)
	require.Error(t, err)
	require.True(t, strings.Contains(err.Error(), "probe") || errors.Is(err, context.Canceled))
}

func TestSmartTTFTFailureEvidenceImmediatelyAvoidsRouteForSession(t *testing.T) {
	cfg := smartTTFTConfig{Enabled: true, DryRun: false, Groups: []int64{21}, Channel: true}
	account := smartTTFTTestAccount(1006, PlatformDeepseek, "https://api.example.test", 1)
	cache := &smartTTFTTestCache{}
	svc := smartTTFTTestService(cache)
	req := newSmartTTFTTestRequest(cfg, 21, account)
	ctx := context.WithValue(context.Background(), smartTTFTContextKey{}, req)
	route, _ := req.route(account, req.model)
	require.NotEmpty(t, route)

	svc.ObserveSmartTTFTFailure(ctx, nil, account, req.model, &UpstreamFailoverError{StatusCode: 524})

	require.Eventually(t, func() bool {
		raw, ok := cache.values[req.sessionKey()]
		if !ok {
			return false
		}
		var st smartSessionState
		if err := smartDecode(raw, &st); err != nil {
			return false
		}
		return st.Avoid == route && st.Until > time.Now().UnixMilli()
	}, 2*time.Second, 10*time.Millisecond, "one 524 failure must create short-lived session avoidance")
}

func TestSmartTTFTFailureStatusOnlyRecordsOperationalFailures(t *testing.T) {
	for _, err := range []error{
		&UpstreamFailoverError{StatusCode: 524},
		&UpstreamFailoverError{StatusCode: 504},
		&UpstreamFailoverError{StatusCode: 502},
		context.DeadlineExceeded,
	} {
		_, ok := smartTTFTFailureStatus(err)
		require.True(t, ok, "error %v", err)
	}
	for _, err := range []error{
		nil,
		&UpstreamFailoverError{StatusCode: 400},
		&UpstreamFailoverError{StatusCode: 413},
		&UpstreamFailoverError{StatusCode: 429},
		context.Canceled,
	} {
		_, ok := smartTTFTFailureStatus(err)
		require.False(t, ok, "error %v", err)
	}
}

func TestSmartTTFTPostOutputFailureRecordsAndClearsSessionSticky(t *testing.T) {
	cfg := smartTTFTConfig{Enabled: true, DryRun: false, Groups: []int64{21}, Channel: true}
	one := smartTTFTTestAccount(1158, PlatformOpenAI, "https://one.example.com/v1", 1)
	two := smartTTFTTestAccount(1047, PlatformOpenAI, "https://two.example.com/v1", 2)
	cache := &smartTTFTTestCache{}
	svc := smartTTFTTestService(cache)
	req := newSmartTTFTTestRequest(cfg, 21, one)
	ctx := context.WithValue(context.Background(), smartTTFTContextKey{}, req)
	route, _ := req.route(one, req.model)
	require.NotEmpty(t, route)

	// This is the shape used for a post-output/internal 502 fallback that was
	// not an UpstreamFailoverError. It must still become next-request evidence.
	svc.ObserveSmartTTFTFailureStatus(ctx, nil, one, req.model, http.StatusBadGateway)

	require.Eventually(t, func() bool {
		raw, ok := cache.values[req.sessionKey()]
		if !ok {
			return false
		}
		var st smartSessionState
		if err := smartDecode(raw, &st); err != nil {
			return false
		}
		return st.Avoid == route && st.Until > time.Now().UnixMilli()
	}, 2*time.Second, 10*time.Millisecond)

	svc.rateLimitService.tempUnschedCache = cache
	scheduleReq := OpenAIAccountScheduleRequest{
		GroupID: &req.group, Platform: PlatformOpenAI, RequestedModel: req.model,
		StickyAccountID: one.ID,
	}
	got := svc.applySmartTTFTSelection(ctx, &scheduleReq, []*Account{one, two})
	require.Len(t, got, 1)
	require.Equal(t, two.ID, got[0].ID)
	require.Zero(t, scheduleReq.StickyAccountID, "next request must clear the failed session sticky binding")

	// Request-scoped 4xx must not create failure evidence.
	svc.ObserveSmartTTFTFailureStatus(ctx, nil, two, req.model, http.StatusBadRequest)
}
