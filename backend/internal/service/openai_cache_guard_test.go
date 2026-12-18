package service

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestParseOpenAICacheGuardSettings(t *testing.T) {
	t.Run("empty uses safe defaults", func(t *testing.T) {
		cfg, err := parseOpenAICacheGuardSettings("")
		require.NoError(t, err)
		require.False(t, cfg.Enabled)
		require.True(t, cfg.DryRun)
		require.Equal(t, []int64{5}, cfg.GroupIDs)
		require.Equal(t, 10, cfg.SampleRequests)
		require.InDelta(t, 0.80, cfg.MinCacheHitRate, 1e-9)
		require.Equal(t, 1024, cfg.MinPromptTokens)
		require.Equal(t, []string{"AsyncOpenAI/Python"}, cfg.IgnoreZeroCacheUserAgentPrefixes)
		require.Equal(t, 24*time.Hour, cfg.SessionTTL)
	})

	t.Run("invalid json returns defaults and error", func(t *testing.T) {
		cfg, err := parseOpenAICacheGuardSettings("{not json")
		require.Error(t, err)
		require.False(t, cfg.Enabled)
		require.True(t, cfg.DryRun)
	})

	t.Run("overrides are normalized and clamped", func(t *testing.T) {
		cfg, err := parseOpenAICacheGuardSettings(`{
			"enabled":true,
			"dry_run":false,
			"group_ids":[5,5,-1,12],
			"sample_requests":999,
			"min_cache_hit_rate":2,
			"min_prompt_tokens":-5,
			"ignore_zero_cache_user_agent_prefixes":[" AsyncOpenAI/Python ","asyncopenai/python","Kelivo"],
			"session_ttl_seconds":1
		}`)
		require.NoError(t, err)
		require.True(t, cfg.Enabled)
		require.False(t, cfg.DryRun)
		require.Equal(t, []int64{5, 12}, cfg.GroupIDs)
		require.Equal(t, 100, cfg.SampleRequests)
		require.Equal(t, 1.0, cfg.MinCacheHitRate)
		require.Equal(t, 0, cfg.MinPromptTokens)
		require.Equal(t, []string{"AsyncOpenAI/Python", "Kelivo"}, cfg.IgnoreZeroCacheUserAgentPrefixes)
		require.Equal(t, 60*time.Second, cfg.SessionTTL)
	})

	t.Run("explicit empty ignore list disables UA exemption", func(t *testing.T) {
		cfg, err := parseOpenAICacheGuardSettings(`{"ignore_zero_cache_user_agent_prefixes":[]}`)
		require.NoError(t, err)
		require.Empty(t, cfg.IgnoreZeroCacheUserAgentPrefixes)
	})

	t.Run("empty group list keeps safe default group 5", func(t *testing.T) {
		cfg, err := parseOpenAICacheGuardSettings(`{"group_ids":[]}`)
		require.NoError(t, err)
		require.Equal(t, []int64{5}, cfg.GroupIDs)
	})
}

func TestOpenAICacheGuardScope(t *testing.T) {
	cfg := defaultOpenAICacheGuardSettings()
	require.True(t, openAICacheGuardAccountInScope([]int64{5}, cfg))
	require.True(t, openAICacheGuardAccountInScope([]int64{12, 5}, cfg))
	require.False(t, openAICacheGuardAccountInScope([]int64{12}, cfg))
	require.False(t, openAICacheGuardAccountInScope(nil, cfg))

	cfg.GroupIDs = []int64{5, 7}
	require.True(t, openAICacheGuardAccountInScope([]int64{7}, cfg))
}

func TestOpenAICacheGuardZeroCacheIgnored(t *testing.T) {
	cfg := defaultOpenAICacheGuardSettings()
	require.True(t, openAICacheGuardZeroCacheIgnored("AsyncOpenAI/Python 2.48.0", cfg))
	require.True(t, openAICacheGuardZeroCacheIgnored("asyncopenai/python", cfg))
	require.False(t, openAICacheGuardZeroCacheIgnored("Codex Desktop/0.178.0-alpha.5", cfg))
	require.False(t, openAICacheGuardZeroCacheIgnored("", cfg))

	cfg.IgnoreZeroCacheUserAgentPrefixes = nil
	require.False(t, openAICacheGuardZeroCacheIgnored("AsyncOpenAI/Python 2.48.0", cfg))
}

func TestShouldStopOpenAICacheGuardSession(t *testing.T) {
	cfg := defaultOpenAICacheGuardSettings()
	cfg.Enabled = true

	t.Run("below 80% at the 10th request stops", func(t *testing.T) {
		// 10 requests x 10,000 prompt with 7,900 cached each = 79%.
		snapshot := OpenAICacheGuardSessionSnapshot{Count: 10, PromptTokens: 100_000, CacheReadTokens: 79_000}
		rate, stop := shouldStopOpenAICacheGuardSession(snapshot, cfg)
		require.InDelta(t, 0.79, rate, 1e-9)
		require.True(t, stop)
	})

	t.Run("exactly 80% does not stop", func(t *testing.T) {
		snapshot := OpenAICacheGuardSessionSnapshot{Count: 10, PromptTokens: 100_000, CacheReadTokens: 80_000}
		rate, stop := shouldStopOpenAICacheGuardSession(snapshot, cfg)
		require.InDelta(t, 0.80, rate, 1e-9)
		require.False(t, stop)
	})

	t.Run("only evaluates at the configured request count", func(t *testing.T) {
		_, stop := shouldStopOpenAICacheGuardSession(OpenAICacheGuardSessionSnapshot{Count: 9, PromptTokens: 100_000, CacheReadTokens: 0}, cfg)
		require.False(t, stop)
		_, stop = shouldStopOpenAICacheGuardSession(OpenAICacheGuardSessionSnapshot{Count: 11, PromptTokens: 100_000, CacheReadTokens: 0}, cfg)
		require.False(t, stop)
	})

	t.Run("zero prompt tokens never stops", func(t *testing.T) {
		_, stop := shouldStopOpenAICacheGuardSession(OpenAICacheGuardSessionSnapshot{Count: 10}, cfg)
		require.False(t, stop)
	})

	t.Run("custom threshold and request count", func(t *testing.T) {
		cfg := cfg
		cfg.SampleRequests = 5
		cfg.MinCacheHitRate = 0.5
		rate, stop := shouldStopOpenAICacheGuardSession(OpenAICacheGuardSessionSnapshot{Count: 5, PromptTokens: 1000, CacheReadTokens: 499}, cfg)
		require.InDelta(t, 0.499, rate, 1e-9)
		require.True(t, stop)
	})
}
