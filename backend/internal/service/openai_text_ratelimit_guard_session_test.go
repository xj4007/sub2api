package service

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestParseOpenAITextRateLimitGuardSettings_SessionTripDefaults(t *testing.T) {
	cfg, err := parseOpenAITextRateLimitGuardSettings(`{"enabled":true,"dry_run":false,"models":{"mode":"text_default"}}`)
	require.NoError(t, err)

	require.False(t, cfg.SessionTrip.Enabled, "会话触发默认关闭")
	require.True(t, cfg.SessionTrip.DryRun, "会话触发默认 dry_run")
	require.Equal(t, 30*time.Second, cfg.SessionTrip.TTFT)
	require.Equal(t, 3, cfg.SessionTrip.Consecutive)
	require.Equal(t, 15*time.Minute, cfg.SessionTrip.StreakTTL)
}

func TestParseOpenAITextRateLimitGuardSettings_SessionTripOverrides(t *testing.T) {
	raw := `{"enabled":true,"dry_run":false,"session_trip":{"enabled":true,"dry_run":false,"ttft_ms":20000,"consecutive":2,"streak_ttl_seconds":600}}`
	cfg, err := parseOpenAITextRateLimitGuardSettings(raw)
	require.NoError(t, err)

	require.True(t, cfg.SessionTrip.Enabled)
	require.False(t, cfg.SessionTrip.DryRun)
	require.Equal(t, 20*time.Second, cfg.SessionTrip.TTFT)
	require.Equal(t, 2, cfg.SessionTrip.Consecutive)
	require.Equal(t, 10*time.Minute, cfg.SessionTrip.StreakTTL)

	// 账号级规则不受影响。
	require.True(t, cfg.Enabled)
	require.False(t, cfg.DryRun)
	require.Equal(t, 8, cfg.Fast.TTFT30Count)
}

func TestParseOpenAITextRateLimitGuardSettings_SessionTripClamps(t *testing.T) {
	raw := `{"session_trip":{"ttft_ms":1,"consecutive":9999,"streak_ttl_seconds":1}}`
	cfg, err := parseOpenAITextRateLimitGuardSettings(raw)
	require.NoError(t, err)

	require.Equal(t, time.Second, cfg.SessionTrip.TTFT, "ttft_ms 下限 1000ms")
	require.Equal(t, 64, cfg.SessionTrip.Consecutive, "consecutive 上限 64")
	require.Equal(t, time.Minute, cfg.SessionTrip.StreakTTL, "streak_ttl_seconds 下限 60s")
}

func TestOpenAITextGuardSessionSlow(t *testing.T) {
	cfg := defaultOpenAITextRateLimitGuardSettings()
	cfg.SessionTrip.TTFT = 30 * time.Second
	cfg.Fast.ColdTTFT = 30 * time.Second

	cases := []struct {
		name       string
		sample     OpenAITextGuardSample
		wantSlow   bool
		wantIgnore bool
	}{
		{"fast sample resets", OpenAITextGuardSample{TTFTMs: 12000}, false, false},
		{"boundary counts as slow", OpenAITextGuardSample{TTFTMs: 30000}, true, false},
		{"slow sample", OpenAITextGuardSample{TTFTMs: 96489}, true, false},
		{"cold below cold threshold is ignored", OpenAITextGuardSample{TTFTMs: 20000, Cold: true}, false, true},
		{"cold above cold threshold counts", OpenAITextGuardSample{TTFTMs: 41246, Cold: true}, true, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			slow, ignore := openAITextGuardSessionSlow(tc.sample, cfg)
			require.Equal(t, tc.wantSlow, slow)
			require.Equal(t, tc.wantIgnore, ignore)
		})
	}
}
