package service

import (
	"encoding/csv"
	"errors"
	"fmt"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestIsOpenAITextModelForRateLimitGuard(t *testing.T) {
	cfg := defaultOpenAITextRateLimitGuardSettings()

	for _, model := range []string{"gpt-6.3-astra", "gpt-6.2-sol", "gpt-5.6-sol", "GPT-6.3-Astra "} {
		require.True(t, isOpenAITextModelForRateLimitGuard(model, cfg), model)
	}
	for _, model := range []string{"", "   ", "gpt-image-2.5-flare", "grok-imagine-image", "gpt-5.3-codex-spark", "text-embedding-3-large", "whisper-1", "tts-1", "omni-moderation-latest", "dall-e-3", "sora-1", "gpt-realtime-preview"} {
		require.False(t, isOpenAITextModelForRateLimitGuard(model, cfg), model)
	}

	allow := cfg
	allow.ModelsMode = "allowlist"
	allow.AllowPrefixes = []string{"gpt-6.3-astra", "gpt-6.2-sol"}
	require.True(t, isOpenAITextModelForRateLimitGuard("gpt-6.3-astra", allow))
	require.True(t, isOpenAITextModelForRateLimitGuard("gpt-6.3-astra-2026-01-01", allow))
	require.False(t, isOpenAITextModelForRateLimitGuard("gpt-5.6-sol", allow))
	require.False(t, isOpenAITextModelForRateLimitGuard("gpt-image-2", allow), "hard deny survives allowlist")
}

func TestParseOpenAITextRateLimitGuardSettings(t *testing.T) {
	t.Run("empty uses safe defaults", func(t *testing.T) {
		cfg, err := parseOpenAITextRateLimitGuardSettings("")
		require.NoError(t, err)
		require.False(t, cfg.Enabled)
		require.True(t, cfg.DryRun)
		require.Equal(t, 5*time.Minute, cfg.Cooldown)
		require.Equal(t, 5*time.Minute, cfg.MinCooldown)
		require.Equal(t, 10*time.Minute, cfg.MaxCooldown)
		require.Equal(t, 10*time.Minute, cfg.Fast.Lookback)
		require.Equal(t, 30*time.Second, cfg.Fast.TTFT30)
		require.Equal(t, 8, cfg.Fast.TTFT30Count)
		require.Equal(t, 30*time.Second, cfg.Fast.ColdTTFT)
		require.Equal(t, 32, cfg.Fast.MaxSamples)
		require.True(t, cfg.BackoffEnabled)
		require.Equal(t, 2, cfg.MaxConcurrentCooledPerModel)
		require.Equal(t, 2, cfg.MinAvailableAccountsPerModel)
	})

	t.Run("invalid json falls back to defaults", func(t *testing.T) {
		cfg, err := parseOpenAITextRateLimitGuardSettings("{not json")
		require.Error(t, err)
		require.False(t, cfg.Enabled)
		require.True(t, cfg.DryRun)
	})

	t.Run("overrides are clamped and max samples covers counts", func(t *testing.T) {
		cfg, err := parseOpenAITextRateLimitGuardSettings(`{"enabled":true,"dry_run":false,"account_allowlist":[1102],"cooldown_minutes":5,"min_cooldown_minutes":1,"max_cooldown_minutes":15,"min_available_accounts_per_model":5,"fast":{"lookback_seconds":10,"ttft30_ms":50,"ttft30_count":4,"cold_ttft_ms":0,"max_samples":8}}`)
		require.NoError(t, err)
		require.True(t, cfg.Enabled)
		require.False(t, cfg.DryRun)
		require.Equal(t, []int64{1102}, cfg.AccountAllowlist)
		require.Equal(t, 5*time.Minute, cfg.Cooldown)
		require.Equal(t, time.Minute, cfg.MinCooldown)
		require.Equal(t, 15*time.Minute, cfg.MaxCooldown)
		require.Equal(t, 5, cfg.MinAvailableAccountsPerModel)
		require.Equal(t, time.Minute, cfg.Fast.Lookback, "lookback floor")
		require.Equal(t, time.Second, cfg.Fast.TTFT30, "ttft floor")
		require.Equal(t, 4, cfg.Fast.TTFT30Count)
		require.Equal(t, time.Duration(0), cfg.Fast.ColdTTFT, "0 disables counting cold samples below threshold")
		require.Equal(t, 8, cfg.Fast.MaxSamples)
	})

	t.Run("cooldown clamped to max", func(t *testing.T) {
		cfg, err := parseOpenAITextRateLimitGuardSettings(`{"cooldown_minutes":9999,"min_cooldown_minutes":5,"max_cooldown_minutes":30}`)
		require.NoError(t, err)
		require.Equal(t, 30*time.Minute, cfg.Cooldown)
	})

	t.Run("deny prefixes merge by default and replace on demand", func(t *testing.T) {
		merged, err := parseOpenAITextRateLimitGuardSettings(`{"models":{"deny_prefixes":[]}}`)
		require.NoError(t, err)
		require.Contains(t, merged.DenyPrefixes, "text-embedding-", "explicit [] still merges built-in defaults")

		merged, err = parseOpenAITextRateLimitGuardSettings(`{"models":{"deny_prefixes":["my-audio-"]}}`)
		require.NoError(t, err)
		require.Contains(t, merged.DenyPrefixes, "my-audio-")
		require.Contains(t, merged.DenyPrefixes, "whisper-")

		replaced, err := parseOpenAITextRateLimitGuardSettings(`{"models":{"deny_prefixes":["my-audio-"],"deny_mode":"replace"}}`)
		require.NoError(t, err)
		require.Equal(t, []string{"my-audio-"}, replaced.DenyPrefixes)

		null, err := parseOpenAITextRateLimitGuardSettings(`{"models":{"deny_prefixes":null}}`)
		require.NoError(t, err)
		require.Contains(t, null.DenyPrefixes, "text-embedding-")
	})
}

func TestOpenAITextGuardAccountAllowed(t *testing.T) {
	cfg := defaultOpenAITextRateLimitGuardSettings()
	require.True(t, openAITextGuardAccountAllowed(cfg, 1102), "empty allowlist means all accounts")

	cfg.AccountAllowlist = []int64{1102}
	require.True(t, openAITextGuardAccountAllowed(cfg, 1102))
	require.False(t, openAITextGuardAccountAllowed(cfg, 1098))

	cfg.AccountDenylist = []int64{1102}
	require.False(t, openAITextGuardAccountAllowed(cfg, 1102), "denylist wins")
}

func TestOpenAITextGuardCooldownForBackoff(t *testing.T) {
	cfg := defaultOpenAITextRateLimitGuardSettings()

	require.Equal(t, 5*time.Minute, openAITextGuardCooldownFor(cfg, 1))
	require.Equal(t, 10*time.Minute, openAITextGuardCooldownFor(cfg, 2), "backoff capped to max 10 minutes")
	require.Equal(t, 10*time.Minute, openAITextGuardCooldownFor(cfg, 3))
	require.Equal(t, 10*time.Minute, openAITextGuardCooldownFor(cfg, 9), "capped at max")

	cfg.BackoffEnabled = false
	require.Equal(t, 5*time.Minute, openAITextGuardCooldownFor(cfg, 5))
}

func sample(eventMs int64, ttftMs int) OpenAITextGuardSample {
	return OpenAITextGuardSample{EventMs: eventMs, TTFTMs: ttftMs}
}

func TestEvaluateOpenAITextGuardTrigger(t *testing.T) {
	cfg := defaultOpenAITextRateLimitGuardSettings()
	params := openAITextGuardTriggerParamsFor(cfg)

	t.Run("seven samples at 30s do not trip, eighth does", func(t *testing.T) {
		own := make([]OpenAITextGuardSample, 0, 8)
		for i := 0; i < 7; i++ {
			own = append(own, sample(int64(i+1), 30_000))
		}
		require.False(t, evaluateOpenAITextGuardTrigger(own, params).Trip, "7 is below the 8-sample threshold")
		own = append(own, sample(8, 30_000))
		decision := evaluateOpenAITextGuardTrigger(own, params)
		require.True(t, decision.Trip)
		require.Equal(t, "ttft30_count", decision.Reason)
		require.Equal(t, 8, decision.Slow30)
		require.Equal(t, 8, decision.SlowSamples)
	})

	t.Run("20s samples no longer count", func(t *testing.T) {
		own := make([]OpenAITextGuardSample, 0, 20)
		for i := 0; i < 20; i++ {
			own = append(own, sample(int64(i+1), 20_000))
		}
		require.False(t, evaluateOpenAITextGuardTrigger(own, params).Trip)
	})

	t.Run("below 30s does not count", func(t *testing.T) {
		own := make([]OpenAITextGuardSample, 0, 8)
		for i := 0; i < 8; i++ {
			own = append(own, sample(int64(i+1), 29_999))
		}
		require.False(t, evaluateOpenAITextGuardTrigger(own, params).Trip)
	})

	t.Run("threshold is inclusive at exactly 30s", func(t *testing.T) {
		own := make([]OpenAITextGuardSample, 0, 8)
		for i := 0; i < 8; i++ {
			own = append(own, sample(int64(i+1), 30_000))
		}
		require.True(t, evaluateOpenAITextGuardTrigger(own, params).Trip)
	})

	t.Run("cold samples below the cold threshold are skipped", func(t *testing.T) {
		own := make([]OpenAITextGuardSample, 0, 8)
		for i := 0; i < 8; i++ {
			own = append(own, OpenAITextGuardSample{EventMs: int64(i + 1), TTFTMs: 25_000, Cold: true})
		}
		decision := evaluateOpenAITextGuardTrigger(own, params)
		require.False(t, decision.Trip)
		require.Equal(t, 0, decision.Slow30)
	})

	t.Run("cold samples at or above the cold threshold count", func(t *testing.T) {
		own := make([]OpenAITextGuardSample, 0, 8)
		for i := 0; i < 8; i++ {
			own = append(own, OpenAITextGuardSample{EventMs: int64(i + 1), TTFTMs: 31_000, Cold: true})
		}
		decision := evaluateOpenAITextGuardTrigger(own, params)
		require.True(t, decision.Trip)
		require.Equal(t, "ttft30_count", decision.Reason)
	})

	t.Run("failed samples count", func(t *testing.T) {
		own := make([]OpenAITextGuardSample, 0, 8)
		for i := 0; i < 8; i++ {
			own = append(own, OpenAITextGuardSample{EventMs: int64(i + 1), Bad: true})
		}
		decision := evaluateOpenAITextGuardTrigger(own, params)
		require.True(t, decision.Trip)
		require.Equal(t, "ttft30_count", decision.Reason)
		require.Equal(t, 8, decision.Slow30)
	})

	t.Run("custom threshold and count", func(t *testing.T) {
		custom := params
		custom.TTFT30Count = 3
		own := []OpenAITextGuardSample{sample(1, 30_000), sample(2, 30_000), sample(3, 30_000)}
		require.True(t, evaluateOpenAITextGuardTrigger(own, custom).Trip)
	})
}

// ---------------------------------------------------------------------------
// 离线回放
// ---------------------------------------------------------------------------

type openAITextGuardReplayTrip struct {
	accountID int64
	model     string
	eventMs   int64
	reason    string
	cooldown  time.Duration
}

type openAITextGuardSimPair struct {
	samples        []OpenAITextGuardSample
	state          OpenAITextGuardState
	trippedUntilMs int64
}

// openAITextGuardReplay 复刻线上 v2 判定：按事件时间维护每个 (账号, 模型) 的近期样本
// （lookback + max_samples），用与线上相同的纯函数判定；simulate=true 时额外模拟冷却、
// 退避、并发冷却上限与 tripped 去重（冷却期内该 (账号, 模型) 不会有新样本）。
// simulate=false 为 detection-only。
type openAITextGuardReplay struct {
	cfg      openAITextRateLimitGuardSettings
	simulate bool
	pairs    map[string]map[int64]*openAITextGuardSimPair
	trips    []openAITextGuardReplayTrip
}

func newOpenAITextGuardReplay(cfg openAITextRateLimitGuardSettings, simulate bool) *openAITextGuardReplay {
	return &openAITextGuardReplay{cfg: cfg, simulate: simulate, pairs: make(map[string]map[int64]*openAITextGuardSimPair)}
}

func (r *openAITextGuardReplay) pair(accountID int64, model string) *openAITextGuardSimPair {
	if r.pairs[model] == nil {
		r.pairs[model] = make(map[int64]*openAITextGuardSimPair)
	}
	if r.pairs[model][accountID] == nil {
		r.pairs[model][accountID] = &openAITextGuardSimPair{}
	}
	return r.pairs[model][accountID]
}

func (r *openAITextGuardReplay) window(pair *openAITextGuardSimPair, nowMs int64) []OpenAITextGuardSample {
	since := nowMs - r.cfg.Fast.Lookback.Milliseconds()
	if r.simulate && pair.state.IgnoreBeforeMs+1 > since {
		since = pair.state.IgnoreBeforeMs + 1
	}
	out := make([]OpenAITextGuardSample, 0, len(pair.samples))
	for _, s := range pair.samples {
		if s.EventMs >= since {
			out = append(out, s)
		}
	}
	return out
}

func (r *openAITextGuardReplay) feed(accountID int64, model string, s OpenAITextGuardSample) {
	pair := r.pair(accountID, model)
	nowMs := s.EventMs
	if r.simulate && nowMs < pair.state.CooldownUntilMs {
		return // 冷却期内该 (账号, 模型) 不参与调度，也就不会有新样本
	}
	pair.samples = append(pair.samples, s)
	if len(pair.samples) > r.cfg.Fast.MaxSamples {
		pair.samples = pair.samples[len(pair.samples)-r.cfg.Fast.MaxSamples:]
	}

	own := r.window(pair, nowMs)
	decision := evaluateOpenAITextGuardTrigger(own, openAITextGuardTriggerParamsFor(r.cfg))
	if !decision.Trip {
		return
	}

	cooldown := time.Duration(0)
	if r.simulate {
		cooled := 0
		for peerID, peer := range r.pairs[model] {
			if peerID != accountID && peer.state.CooldownUntilMs > nowMs {
				cooled++
			}
		}
		if cooled >= r.cfg.MaxConcurrentCooledPerModel || nowMs < pair.trippedUntilMs {
			return
		}
		trips := openAITextGuardNextTrips(pair.state, nowMs, r.cfg)
		cooldown = openAITextGuardCooldownFor(r.cfg, trips)
		pair.state.Trips = trips
		pair.state.LastTripMs = nowMs
		pair.state.CooldownUntilMs = nowMs + cooldown.Milliseconds()
		pair.state.IgnoreBeforeMs = nowMs
		pair.trippedUntilMs = nowMs + cooldown.Milliseconds() + 60_000
	}
	r.trips = append(r.trips, openAITextGuardReplayTrip{accountID: accountID, model: model, eventMs: nowMs, reason: decision.Reason, cooldown: cooldown})
}

func loadOpenAITextGuardReplayFixture(t *testing.T) []openAITextGuardEvent {
	t.Helper()
	file, err := os.Open("testdata/openai_text_guard/05-replay-events.csv")
	if os.IsNotExist(err) {
		t.Skipf("replay fixture missing; regenerate with 05-replay-queries.sql Q6 (\\copy) into internal/service/testdata/openai_text_guard/")
	}
	require.NoError(t, err)
	defer func() { _ = file.Close() }()

	reader := csv.NewReader(file)
	records, err := reader.ReadAll()
	require.NoError(t, err)
	require.Greater(t, len(records), 1)

	events := make([]openAITextGuardEvent, 0, len(records)-1)
	for _, record := range records[1:] {
		require.Len(t, record, 6)
		createdAt, parseErr := time.Parse(time.RFC3339Nano, record[0])
		require.NoError(t, parseErr)
		accountID, parseErr := strconv.ParseInt(record[1], 10, 64)
		require.NoError(t, parseErr)
		ttftMs, parseErr := strconv.Atoi(record[3])
		require.NoError(t, parseErr)
		events = append(events, openAITextGuardEvent{
			accountID: accountID,
			model:     record[2],
			eventMs:   createdAt.UnixMilli(),
			ttftMs:    ttftMs,
		})
	}
	return events
}

func runOpenAITextGuardReplay(t *testing.T, simulate bool) *openAITextGuardReplay {
	t.Helper()
	events := loadOpenAITextGuardReplayFixture(t)
	cfg := defaultOpenAITextRateLimitGuardSettings()
	replay := newOpenAITextGuardReplay(cfg, simulate)
	for _, event := range events {
		if !isOpenAITextModelForRateLimitGuard(event.model, cfg) {
			continue
		}
		// 回放夹具没有 token 明细，冷启动豁免在回放中不生效（按普通样本判定）。
		replay.feed(event.accountID, event.model, OpenAITextGuardSample{EventMs: event.eventMs, TTFTMs: event.ttftMs})
	}
	return replay
}

func openAITextGuardReplayTripsFor(replay *openAITextGuardReplay, accountID int64) []openAITextGuardReplayTrip {
	out := make([]openAITextGuardReplayTrip, 0, len(replay.trips))
	for _, trip := range replay.trips {
		if trip.accountID == accountID {
			out = append(out, trip)
		}
	}
	return out
}

var openAITextGuardReplayZone = time.FixedZone("CST", 8*3600)

func openAITextGuardReplayTime(trip openAITextGuardReplayTrip) time.Time {
	return time.UnixMilli(trip.eventMs).In(openAITextGuardReplayZone)
}

// TestOpenAITextGuardReplayDetectsAccount1102 用 2026-12-14~12-16 的真实逐事件样本
// 回放当前默认触发规则（detection-only：不模拟冷却，因此命中后会连续触发）。
func TestOpenAITextGuardReplayDetectsAccount1102(t *testing.T) {
	replay := runOpenAITextGuardReplay(t, false)
	trips := openAITextGuardReplayTripsFor(replay, 1102)
	require.NotEmpty(t, trips)

	shanghai := openAITextGuardReplayZone
	baselineStart := time.Date(2026, 12, 16, 0, 0, 0, 0, shanghai)
	baselineEnd := time.Date(2026, 12, 16, 9, 0, 0, 0, shanghai)
	var saw30 bool
	for _, trip := range trips {
		at := openAITextGuardReplayTime(trip)
		require.False(t, at.After(baselineStart) && at.Before(baselineEnd),
			"healthy baseline (12-16 00:00-09:00) must not trip: %s", at.Format("2006-01-02 15:04:05"))
		if at.Format("15:04:05") == "13:50:18" && trip.reason == "ttft30_count" {
			saw30 = true
		}
	}
	require.True(t, saw30, "expected 1102 ttft30_count trip at 13:50:18 under 10min x 8 rule")
	t.Logf("detection-only: total trips=%d, 1102 trips=%d", len(replay.trips), len(trips))
}

// TestOpenAITextGuardReplayProductionSimulation 在回放里模拟冷却、退避、并发冷却上限
// 与 tripped 去重，验证线上行为：健康基线不触发，事故窗口内能检测并暂停。
func TestOpenAITextGuardReplayProductionSimulation(t *testing.T) {
	replay := runOpenAITextGuardReplay(t, true)
	trips := openAITextGuardReplayTripsFor(replay, 1102)
	require.NotEmpty(t, trips)

	shanghai := openAITextGuardReplayZone
	dayStart := time.Date(2026, 12, 16, 0, 0, 0, 0, shanghai)
	dayEnd := dayStart.Add(24 * time.Hour)
	baselineEnd := time.Date(2026, 12, 16, 9, 0, 0, 0, shanghai)
	incidentStart := time.Date(2026, 12, 16, 13, 45, 15, 0, shanghai)
	incidentEnd := time.Date(2026, 12, 16, 14, 46, 27, 0, shanghai)

	var dayTrips []openAITextGuardReplayTrip
	incidentTrips := 0
	for _, trip := range trips {
		at := openAITextGuardReplayTime(trip)
		require.False(t, at.After(dayStart) && at.Before(baselineEnd),
			"healthy baseline (00:00-09:00) must not trip: %s", at.Format("15:04:05"))
		if at.After(dayStart) && at.Before(dayEnd) {
			dayTrips = append(dayTrips, trip)
			t.Logf("1102 trip at %s reason=%s cooldown=%s", at.Format("15:04:05"), trip.reason, trip.cooldown)
		}
		if at.After(incidentStart) && at.Before(incidentEnd) {
			incidentTrips++
		}
	}
	require.NotEmpty(t, dayTrips)
	require.LessOrEqual(t, len(dayTrips), 8, "cooldown/backoff must keep the daily trip count bounded")
	require.GreaterOrEqual(t, incidentTrips, 1, "the 13:45-14:46 incident window must trigger at least once")
	require.LessOrEqual(t, incidentTrips, 4, "the incident window should be bounded by cooldown/backoff")
	t.Logf("production simulation: total trips=%d, 1102 trips on 12-16=%d, incident trips=%d",
		len(replay.trips), len(dayTrips), incidentTrips)
}

func TestOpenAITextGuardShouldCountFailure(t *testing.T) {
	require.True(t, openAITextGuardShouldCountFailure(nil))
	require.True(t, openAITextGuardShouldCountFailure(errors.New("context deadline exceeded")))
	require.False(t, openAITextGuardShouldCountFailure(&UpstreamFailoverError{StatusCode: 429}))
	require.False(t, openAITextGuardShouldCountFailure(&UpstreamFailoverError{StatusCode: 400}))
	require.False(t, openAITextGuardShouldCountFailure(&UpstreamFailoverError{StatusCode: 500}))
	require.False(t, openAITextGuardShouldCountFailure(&UpstreamFailoverError{StatusCode: 503}))
	require.True(t, openAITextGuardShouldCountFailure(&UpstreamFailoverError{StatusCode: 0}))
	require.True(t, openAITextGuardShouldCountFailure(fmt.Errorf("wrap: %w", &UpstreamFailoverError{StatusCode: 0})))
}
