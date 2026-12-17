package service

import (
	"encoding/csv"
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
		require.Equal(t, 15*time.Minute, cfg.Cooldown)
		require.Equal(t, 5, cfg.Fast.WindowSamples)
		require.Equal(t, 3, cfg.Fast.MinSlowSamples)
		require.Equal(t, 10*time.Second, cfg.Fast.TTFT)
		require.Equal(t, 3.0, cfg.Fast.PeerMultiplier)
		require.Equal(t, 30*time.Second, cfg.Fast.ColdTTFT)
		require.True(t, cfg.BackoffEnabled)
		require.Equal(t, 2, cfg.MaxConcurrentCooledPerModel)
	})

	t.Run("invalid json falls back to defaults", func(t *testing.T) {
		cfg, err := parseOpenAITextRateLimitGuardSettings("{not json")
		require.Error(t, err)
		require.False(t, cfg.Enabled)
		require.True(t, cfg.DryRun)
	})

	t.Run("overrides are clamped", func(t *testing.T) {
		cfg, err := parseOpenAITextRateLimitGuardSettings(`{"enabled":true,"dry_run":false,"account_allowlist":[1102],"cooldown_minutes":9999,"min_cooldown_minutes":5,"max_cooldown_minutes":30,"fast":{"window_samples":3,"min_slow_samples":9,"ttft_ms":10,"peer_multiplier":0.1,"cold_ttft_ms":0}}`)
		require.NoError(t, err)
		require.True(t, cfg.Enabled)
		require.False(t, cfg.DryRun)
		require.Equal(t, []int64{1102}, cfg.AccountAllowlist)
		require.Equal(t, 30*time.Minute, cfg.Cooldown, "cooldown is clamped to max")
		require.Equal(t, 3, cfg.Fast.WindowSamples)
		require.Equal(t, 3, cfg.Fast.MinSlowSamples, "min slow cannot exceed window")
		require.Equal(t, time.Second, cfg.Fast.TTFT, "ttft floor")
		require.Equal(t, 1.0, cfg.Fast.PeerMultiplier, "multiplier floor")
		require.Equal(t, time.Duration(0), cfg.Fast.ColdTTFT, "0 disables cold samples")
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

	require.Equal(t, 15*time.Minute, openAITextGuardCooldownFor(cfg, 1))
	require.Equal(t, 30*time.Minute, openAITextGuardCooldownFor(cfg, 2))
	require.Equal(t, 60*time.Minute, openAITextGuardCooldownFor(cfg, 3))
	require.Equal(t, 60*time.Minute, openAITextGuardCooldownFor(cfg, 9), "capped at max")

	cfg.BackoffEnabled = false
	require.Equal(t, 15*time.Minute, openAITextGuardCooldownFor(cfg, 5))
}

func TestOpenAITextGuardStatePhase(t *testing.T) {
	state := OpenAITextGuardState{CooldownUntilMs: 2000, HalfOpenUntilMs: 3000}
	require.Equal(t, openAITextGuardPhaseCooling, state.phase(1999))
	require.Equal(t, openAITextGuardPhaseHalfOpen, state.phase(2000))
	require.Equal(t, openAITextGuardPhaseHalfOpen, state.phase(2999))
	require.Equal(t, openAITextGuardPhaseHealthy, state.phase(3000))
}

func sample(eventMs int64, ttftMs int) OpenAITextGuardSample {
	return OpenAITextGuardSample{EventMs: eventMs, TTFTMs: ttftMs}
}

func TestEvaluateOpenAITextGuardTrigger(t *testing.T) {
	cfg := defaultOpenAITextRateLimitGuardSettings()
	params := openAITextGuardTriggerParamsFor(cfg, false)

	t.Run("recent slow ratio trips with healthy peers", func(t *testing.T) {
		own := []OpenAITextGuardSample{sample(1, 30_000), sample(2, 4_000), sample(3, 28_000), sample(4, 5_000), sample(5, 40_000)}
		decision := evaluateOpenAITextGuardTrigger(own, []int{5000}, params)
		require.True(t, decision.Trip)
		require.Equal(t, "recent_slow_ratio", decision.Reason)
		require.Equal(t, 3, decision.SlowSamples)
		require.Equal(t, 5000, decision.PeerMedianMs)
	})

	t.Run("absolute threshold alone never trips without peers", func(t *testing.T) {
		own := []OpenAITextGuardSample{sample(1, 12_000), sample(2, 12_000), sample(3, 12_000), sample(4, 12_000), sample(5, 12_000)}
		decision := evaluateOpenAITextGuardTrigger(own, nil, params)
		require.False(t, decision.Trip, "fail-open when peer data is insufficient")
	})

	t.Run("fast peers do not make a normal account look slow", func(t *testing.T) {
		own := []OpenAITextGuardSample{sample(1, 11_000), sample(2, 11_000), sample(3, 11_000), sample(4, 11_000), sample(5, 11_000)}
		decision := evaluateOpenAITextGuardTrigger(own, []int{6000}, params)
		require.False(t, decision.Trip, "11s is below 3x of a 6s peer median")
	})

	t.Run("three consecutive very slow samples trip without peers", func(t *testing.T) {
		own := []OpenAITextGuardSample{sample(1, 31_000), sample(2, 45_000), sample(3, 60_000)}
		decision := evaluateOpenAITextGuardTrigger(own, nil, params)
		require.True(t, decision.Trip)
		require.Equal(t, "consecutive_slow", decision.Reason)
	})

	t.Run("cold samples use the relaxed threshold", func(t *testing.T) {
		cold := OpenAITextGuardSample{EventMs: 1, TTFTMs: 18_000, Cold: true}
		own := []OpenAITextGuardSample{cold, {EventMs: 2, TTFTMs: 18_000, Cold: true}, {EventMs: 3, TTFTMs: 18_000, Cold: true}, sample(4, 3_000), sample(5, 3_000)}
		decision := evaluateOpenAITextGuardTrigger(own, []int{4000}, params)
		require.False(t, decision.Trip, "18s cold prefill is below the 30s cold threshold")
	})

	t.Run("cold samples above the relaxed threshold still count", func(t *testing.T) {
		cold := OpenAITextGuardSample{EventMs: 1, TTFTMs: 35_000, Cold: true}
		own := []OpenAITextGuardSample{cold, {EventMs: 2, TTFTMs: 36_000, Cold: true}, {EventMs: 3, TTFTMs: 33_000, Cold: true}, sample(4, 3_000), sample(5, 3_000)}
		decision := evaluateOpenAITextGuardTrigger(own, []int{4000}, params)
		require.True(t, decision.Trip)
		require.Equal(t, "recent_slow_ratio", decision.Reason)
	})

	t.Run("bad samples count as slow", func(t *testing.T) {
		bad := OpenAITextGuardSample{EventMs: 1, Bad: true}
		own := []OpenAITextGuardSample{bad, {EventMs: 2, Bad: true}, {EventMs: 3, Bad: true}, sample(4, 3_000), sample(5, 3_000)}
		decision := evaluateOpenAITextGuardTrigger(own, []int{4000}, params)
		require.True(t, decision.Trip)
	})

	t.Run("half open uses a more sensitive window", func(t *testing.T) {
		half := openAITextGuardTriggerParamsFor(cfg, true)
		require.Equal(t, 3, half.WindowSamples)
		require.Equal(t, 2, half.MinSlowSamples)
		own := []OpenAITextGuardSample{sample(1, 30_000), sample(2, 4_000), sample(3, 35_000)}
		require.False(t, evaluateOpenAITextGuardTrigger(own, []int{5000}, params).Trip)
		require.True(t, evaluateOpenAITextGuardTrigger(own, []int{5000}, half).Trip)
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

// openAITextGuardReplay 复刻在线判定：按事件时间维护每个 (账号, 模型) 的样本窗口，
// 用同模型其他账号的样本算 peer 中位数，再调用与线上相同的纯函数判定。
// simulate=true 时额外模拟冷却、半开、退避、并发冷却上限与 tripped 去重
// （冷却期内该 (账号, 模型) 不会有新样本）；simulate=false 为 detection-only。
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

func (r *openAITextGuardReplay) window(accountID int64, model string, nowMs int64, limit int, ignoreBeforeMs int64) []OpenAITextGuardSample {
	pair := r.pair(accountID, model)
	since := nowMs - r.cfg.Fast.Lookback.Milliseconds()
	if ignoreBeforeMs+1 > since {
		since = ignoreBeforeMs + 1
	}
	out := make([]OpenAITextGuardSample, 0, len(pair.samples))
	for _, s := range pair.samples {
		if s.EventMs >= since {
			out = append(out, s)
		}
	}
	if limit > 0 && len(out) > limit {
		out = out[len(out)-limit:]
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

	phase := openAITextGuardPhaseHealthy
	if r.simulate {
		phase = pair.state.phase(nowMs)
	}
	params := openAITextGuardTriggerParamsFor(r.cfg, phase == openAITextGuardPhaseHalfOpen)
	limit := params.WindowSamples
	if params.ConsecutiveSlow > limit {
		limit = params.ConsecutiveSlow
	}
	ignoreBefore := int64(0)
	if r.simulate {
		ignoreBefore = pair.state.IgnoreBeforeMs
	}
	own := r.window(accountID, model, nowMs, limit, ignoreBefore)
	if !openAITextGuardHasCandidate(own, params) {
		return
	}

	medians := make([]int, 0, len(r.pairs[model]))
	for peerID := range r.pairs[model] {
		if peerID == accountID {
			continue
		}
		peerSamples := r.window(peerID, model, nowMs, r.cfg.Fast.PeerSampleLimit, 0)
		values := make([]int, 0, len(peerSamples))
		for _, ps := range peerSamples {
			if ps.Bad || ps.TTFTMs <= 0 {
				continue
			}
			values = append(values, ps.TTFTMs)
		}
		if len(values) < r.cfg.Fast.PeerMinSamples {
			continue
		}
		median := openAITextGuardMedian(values)
		if median >= int(r.cfg.Fast.TTFT.Milliseconds()) {
			continue // 与线上 peerMedians 一致：自身已慢的账号不参与基线
		}
		medians = append(medians, median)
	}

	decision := evaluateOpenAITextGuardTrigger(own, medians, params)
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
		cooldown = openAITextGuardCooldownFor(r.cfg, openAITextGuardNextTrips(pair.state, nowMs, r.cfg))
		pair.state.Trips = openAITextGuardNextTrips(pair.state, nowMs, r.cfg)
		pair.state.LastTripMs = nowMs
		pair.state.CooldownUntilMs = nowMs + cooldown.Milliseconds()
		pair.state.HalfOpenUntilMs = 0
		if r.cfg.HalfOpenEnabled {
			pair.state.HalfOpenUntilMs = pair.state.CooldownUntilMs + r.cfg.HalfOpenMinutes.Milliseconds()
		}
		pair.state.IgnoreBeforeMs = nowMs
		pair.trippedUntilMs = nowMs + cooldown.Milliseconds() + 60000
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
// 回放快速触发（detection-only：不模拟冷却/半开，因此命中后会连续触发）。
func TestOpenAITextGuardReplayDetectsAccount1102(t *testing.T) {
	replay := runOpenAITextGuardReplay(t, false)
	trips := openAITextGuardReplayTripsFor(replay, 1102)
	require.NotEmpty(t, trips)

	shanghai := openAITextGuardReplayZone
	windowStart := time.Date(2026, 12, 16, 11, 48, 0, 0, shanghai)
	windowEnd := time.Date(2026, 12, 16, 12, 40, 0, 0, shanghai)
	baselineStart := time.Date(2026, 12, 16, 0, 0, 0, 0, shanghai)
	baselineEnd := time.Date(2026, 12, 16, 9, 0, 0, 0, shanghai)

	firstInWindow := time.Time{}
	for _, trip := range trips {
		at := openAITextGuardReplayTime(trip)
		require.False(t, at.After(baselineStart) && at.Before(baselineEnd),
			"healthy baseline (12-16 00:00-09:00) must not trip: %s", at.Format("2006-01-02 15:04:05"))
		if firstInWindow.IsZero() && at.After(windowStart) && !at.After(windowEnd) {
			firstInWindow = at
		}
	}
	require.False(t, firstInWindow.IsZero(), "expected a trip for 1102 inside 11:48-12:40")
	t.Logf("detection-only: total trips=%d, 1102 trips=%d, first trip in incident window=%s",
		len(replay.trips), len(trips), firstInWindow.Format("15:04:05"))
}

// TestOpenAITextGuardReplayProductionSimulation 在回放里模拟冷却、半开、退避、
// 并发冷却上限与 tripped 去重，验证线上行为：首次暂停落在事故窗口内，且退避后
// 不会在恢复期反复抖动。
func TestOpenAITextGuardReplayProductionSimulation(t *testing.T) {
	replay := runOpenAITextGuardReplay(t, true)
	trips := openAITextGuardReplayTripsFor(replay, 1102)
	require.NotEmpty(t, trips)

	shanghai := openAITextGuardReplayZone
	dayStart := time.Date(2026, 12, 16, 0, 0, 0, 0, shanghai)
	dayEnd := dayStart.Add(24 * time.Hour)
	windowStart := time.Date(2026, 12, 16, 11, 48, 0, 0, shanghai)
	windowEnd := time.Date(2026, 12, 16, 12, 40, 0, 0, shanghai)

	var dayTrips []openAITextGuardReplayTrip
	for _, trip := range trips {
		at := openAITextGuardReplayTime(trip)
		if at.After(dayStart) && at.Before(dayEnd) {
			dayTrips = append(dayTrips, trip)
		}
	}
	require.NotEmpty(t, dayTrips)
	for _, trip := range dayTrips {
		t.Logf("1102 trip at %s reason=%s cooldown=%s", openAITextGuardReplayTime(trip).Format("15:04:05"), trip.reason, trip.cooldown)
	}

	baselineEnd := time.Date(2026, 12, 16, 9, 0, 0, 0, shanghai)
	onsetTrip := time.Time{}
	for _, trip := range dayTrips {
		at := openAITextGuardReplayTime(trip)
		require.False(t, at.Before(baselineEnd), "healthy baseline (00:00-09:00) must not trip: %s", at.Format("15:04:05"))
		if onsetTrip.IsZero() && at.After(windowStart) && !at.After(windowEnd) {
			onsetTrip = at
		}
	}
	require.False(t, onsetTrip.IsZero(), "expected a trip for 1102 inside 11:48-12:40")
	require.LessOrEqual(t, len(dayTrips), 8, "backoff must keep the daily trip count bounded")

	// 事故窗口（13:45:15-14:46:27）内最多再暂停一次，且必须已退避到最长冷却，
	// 这样整个窗口都处在暂停状态，不会在恢复期反复抖动。
	incidentStart := time.Date(2026, 12, 16, 13, 45, 15, 0, shanghai)
	incidentEnd := time.Date(2026, 12, 16, 14, 46, 27, 0, shanghai)
	incidentTrips := 0
	for _, trip := range dayTrips {
		at := openAITextGuardReplayTime(trip)
		if at.After(incidentStart) && at.Before(incidentEnd) {
			incidentTrips++
			require.GreaterOrEqual(t, trip.cooldown, 60*time.Minute, "trip inside the incident window must already be fully backed off")
			require.True(t, at.Sub(incidentStart) <= 3*time.Minute, "incident should be detected within minutes: %s", at.Format("15:04:05"))
		}
	}
	require.LessOrEqual(t, incidentTrips, 1, "the incident window should be covered by a single fully backed-off cooldown")
	t.Logf("production simulation: total trips=%d, 1102 trips on 12-16=%d, onset trip=%s",
		len(replay.trips), len(dayTrips), onsetTrip.Format("15:04:05"))
}
