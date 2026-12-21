package repository

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

const (
	openAICacheGuardV2TestNow     = int64(1_800_000_000) // 2027-01-15 08:00:00 UTC
	openAICacheGuardV2TestBucket  = 3600
	openAICacheGuardV2TestIdleGap = 600
	openAICacheGuardV2TestCap     = 20
	openAICacheGuardV2TestLow     = 800 // 80%
	openAICacheGuardV2TestTTL     = 3600
)

func recordV2Sample(t *testing.T, cache *tempUnschedCache, accountID int64, model, session string, prompt, cacheRead, now int64, cap int) (bool, bool) {
	t.Helper()
	warm, counted, err := cache.RecordOpenAICacheGuardAccountSample(
		context.Background(),
		accountID, model, session,
		prompt, cacheRead, now,
		openAICacheGuardV2TestIdleGap, cap, openAICacheGuardV2TestLow,
		openAICacheGuardV2TestTTL, openAICacheGuardV2TestTTL, openAICacheGuardV2TestTTL, openAICacheGuardV2TestBucket,
	)
	require.NoError(t, err)
	return warm, counted
}

func TestOpenAICacheGuardV2Cache_ColdStartAndWarmSamples(t *testing.T) {
	cache, _ := newOpenAICacheGuardTestStore(t)
	ctx := context.Background()

	warm, counted := recordV2Sample(t, cache, 1123, "gpt-6.2-sol", "s1", 10_000, 9_000, openAICacheGuardV2TestNow, openAICacheGuardV2TestCap)
	require.False(t, warm, "the first request of a session is a cold start")
	require.False(t, counted)

	warm, counted = recordV2Sample(t, cache, 1123, "gpt-6.2-sol", "s1", 10_000, 9_000, openAICacheGuardV2TestNow+30, openAICacheGuardV2TestCap)
	require.True(t, warm)
	require.True(t, counted)

	warm, counted = recordV2Sample(t, cache, 1123, "gpt-6.2-sol", "s1", 10_000, 9_000, openAICacheGuardV2TestNow+30+openAICacheGuardV2TestIdleGap+1, openAICacheGuardV2TestCap)
	require.False(t, warm, "an idle gap longer than idle_gap resets to a cold start")
	require.False(t, counted)

	snapshot, err := cache.GetOpenAICacheGuardAccountWindow(ctx, 1123, openAICacheGuardV2TestNow+60, openAICacheGuardV2TestTTL, openAICacheGuardV2TestBucket)
	require.NoError(t, err)
	require.Equal(t, 1, snapshot.Samples)
	require.Equal(t, int64(10_000), snapshot.PromptTokens)
	require.Equal(t, int64(9_000), snapshot.CacheReadTokens)
	require.Equal(t, 0, snapshot.LowHitSamples)
	require.Equal(t, 1, snapshot.Sessions)
}

func TestOpenAICacheGuardV2Cache_SessionCapAndLowCounter(t *testing.T) {
	cache, _ := newOpenAICacheGuardTestStore(t)
	ctx := context.Background()

	// 会话封顶 2：首笔冷启动后，前两笔 warm 计入窗口，第三笔被封顶丢弃。
	recordV2Sample(t, cache, 1123, "gpt-6.2-sol", "s1", 10_000, 1_000, openAICacheGuardV2TestNow, 2)
	warm, counted := recordV2Sample(t, cache, 1123, "gpt-6.2-sol", "s1", 10_000, 1_000, openAICacheGuardV2TestNow+10, 2)
	require.True(t, warm)
	require.True(t, counted)
	warm, counted = recordV2Sample(t, cache, 1123, "gpt-6.2-sol", "s1", 10_000, 1_000, openAICacheGuardV2TestNow+20, 2)
	require.True(t, warm)
	require.True(t, counted)
	warm, counted = recordV2Sample(t, cache, 1123, "gpt-6.2-sol", "s1", 10_000, 1_000, openAICacheGuardV2TestNow+30, 2)
	require.True(t, warm)
	require.False(t, counted, "samples past the per-session cap are not counted")

	// 另一个会话：首笔冷启动不计入；其后命中率恰好 80% 不算低命中，70% 算。
	recordV2Sample(t, cache, 1123, "gpt-6.2-sol", "s2", 10_000, 9_000, openAICacheGuardV2TestNow, 2)
	recordV2Sample(t, cache, 1123, "gpt-6.2-sol", "s2", 10_000, 8_000, openAICacheGuardV2TestNow+10, 2)
	recordV2Sample(t, cache, 1123, "gpt-6.2-sol", "s2", 10_000, 7_000, openAICacheGuardV2TestNow+20, 2)

	snapshot, err := cache.GetOpenAICacheGuardAccountWindow(ctx, 1123, openAICacheGuardV2TestNow+30, openAICacheGuardV2TestTTL, openAICacheGuardV2TestBucket)
	require.NoError(t, err)
	require.Equal(t, 4, snapshot.Samples)
	require.Equal(t, int64(40_000), snapshot.PromptTokens)
	require.Equal(t, int64(17_000), snapshot.CacheReadTokens)
	require.Equal(t, 3, snapshot.LowHitSamples, "70% and the two 10% samples are low; exactly 80% is not")
	require.Equal(t, 2, snapshot.Sessions)
}

func TestOpenAICacheGuardV2Cache_WindowAndSessionTrimming(t *testing.T) {
	cache, _ := newOpenAICacheGuardTestStore(t)
	ctx := context.Background()

	// 旧样本：10 小时前（首笔冷启动，其后两笔 warm 计入）。
	old := openAICacheGuardV2TestNow - 10*3600
	recordV2Sample(t, cache, 1123, "gpt-6.2-sol", "old-session", 10_000, 1_000, old, openAICacheGuardV2TestCap)
	recordV2Sample(t, cache, 1123, "gpt-6.2-sol", "old-session", 10_000, 1_000, old+10, openAICacheGuardV2TestCap)
	recordV2Sample(t, cache, 1123, "gpt-6.2-sol", "old-session", 10_000, 1_000, old+20, openAICacheGuardV2TestCap)

	// 新样本：当前小时。
	recordV2Sample(t, cache, 1123, "gpt-6.2-sol", "new-session", 10_000, 9_000, openAICacheGuardV2TestNow, openAICacheGuardV2TestCap)
	recordV2Sample(t, cache, 1123, "gpt-6.2-sol", "new-session", 10_000, 9_000, openAICacheGuardV2TestNow+10, openAICacheGuardV2TestCap)
	recordV2Sample(t, cache, 1123, "gpt-6.2-sol", "new-session", 10_000, 9_000, openAICacheGuardV2TestNow+20, openAICacheGuardV2TestCap)

	wide, err := cache.GetOpenAICacheGuardAccountWindow(ctx, 1123, openAICacheGuardV2TestNow+30, 24*3600, openAICacheGuardV2TestBucket)
	require.NoError(t, err)
	require.Equal(t, 4, wide.Samples)
	require.Equal(t, 2, wide.Sessions)

	narrow, err := cache.GetOpenAICacheGuardAccountWindow(ctx, 1123, openAICacheGuardV2TestNow+30, 3600, openAICacheGuardV2TestBucket)
	require.NoError(t, err)
	require.Equal(t, 2, narrow.Samples, "old hourly buckets fall outside the window")
	require.Equal(t, int64(20_000), narrow.PromptTokens)
	require.Equal(t, int64(18_000), narrow.CacheReadTokens)
	require.Equal(t, 1, narrow.Sessions, "sessions outside the window are trimmed")

	// 其他账号互不影响。
	other, err := cache.GetOpenAICacheGuardAccountWindow(ctx, 1044, openAICacheGuardV2TestNow+30, 24*3600, openAICacheGuardV2TestBucket)
	require.NoError(t, err)
	require.Zero(t, other.Samples)
	require.Zero(t, other.Sessions)
}

func TestOpenAICacheGuardV2Cache_PendingAndEvalThrottle(t *testing.T) {
	cache, server := newOpenAICacheGuardTestStore(t)
	ctx := context.Background()

	at, ok, err := cache.GetOpenAICacheGuardAccountPending(ctx, 1123)
	require.NoError(t, err)
	require.False(t, ok)
	require.Zero(t, at)

	require.NoError(t, cache.SetOpenAICacheGuardAccountPending(ctx, 1123, openAICacheGuardV2TestNow, 3600))
	at, ok, err = cache.GetOpenAICacheGuardAccountPending(ctx, 1123)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, openAICacheGuardV2TestNow, at)

	require.NoError(t, cache.DeleteOpenAICacheGuardAccountPending(ctx, 1123))
	_, ok, err = cache.GetOpenAICacheGuardAccountPending(ctx, 1123)
	require.NoError(t, err)
	require.False(t, ok)

	acquired, err := cache.TryAcquireOpenAICacheGuardAccountEval(ctx, 1123, 60)
	require.NoError(t, err)
	require.True(t, acquired)

	acquired, err = cache.TryAcquireOpenAICacheGuardAccountEval(ctx, 1123, 60)
	require.NoError(t, err)
	require.False(t, acquired, "the eval lock throttles repeat evaluations")

	acquired, err = cache.TryAcquireOpenAICacheGuardAccountEval(ctx, 1044, 60)
	require.NoError(t, err)
	require.True(t, acquired, "the throttle is per account")

	server.FastForward(2 * time.Minute)
	acquired, err = cache.TryAcquireOpenAICacheGuardAccountEval(ctx, 1123, 60)
	require.NoError(t, err)
	require.True(t, acquired, "the lock expires by TTL")
}

func TestOpenAICacheGuardV2Cache_StoppedMarkerAndWindowReset(t *testing.T) {
	cache, server := newOpenAICacheGuardTestStore(t)
	ctx := context.Background()

	recordV2Sample(t, cache, 1123, "gpt-6.2-sol", "s1", 10_000, 1_000, openAICacheGuardV2TestNow, openAICacheGuardV2TestCap)
	recordV2Sample(t, cache, 1123, "gpt-6.2-sol", "s1", 10_000, 1_000, openAICacheGuardV2TestNow+10, openAICacheGuardV2TestCap)
	recordV2Sample(t, cache, 1123, "gpt-6.2-sol", "s2", 10_000, 1_000, openAICacheGuardV2TestNow+20, openAICacheGuardV2TestCap)
	recordV2Sample(t, cache, 1123, "gpt-6.2-sol", "s2", 10_000, 1_000, openAICacheGuardV2TestNow+30, openAICacheGuardV2TestCap)

	before, err := cache.GetOpenAICacheGuardAccountWindow(ctx, 1123, openAICacheGuardV2TestNow+40, openAICacheGuardV2TestTTL, openAICacheGuardV2TestBucket)
	require.NoError(t, err)
	require.Equal(t, 2, before.Samples)
	require.Equal(t, 2, before.Sessions)

	require.NoError(t, cache.ResetOpenAICacheGuardAccountWindow(ctx, 1123, openAICacheGuardV2TestNow+40, openAICacheGuardV2TestTTL, openAICacheGuardV2TestBucket))
	after, err := cache.GetOpenAICacheGuardAccountWindow(ctx, 1123, openAICacheGuardV2TestNow+40, openAICacheGuardV2TestTTL, openAICacheGuardV2TestBucket)
	require.NoError(t, err)
	require.Zero(t, after.Samples)
	require.Zero(t, after.PromptTokens)
	require.Zero(t, after.Sessions)

	stopped, err := cache.IsOpenAICacheGuardAccountStopped(ctx, 1123)
	require.NoError(t, err)
	require.False(t, stopped)

	require.NoError(t, cache.SetOpenAICacheGuardAccountStopped(ctx, 1123, 60))
	stopped, err = cache.IsOpenAICacheGuardAccountStopped(ctx, 1123)
	require.NoError(t, err)
	require.True(t, stopped)

	other, err := cache.IsOpenAICacheGuardAccountStopped(ctx, 1044)
	require.NoError(t, err)
	require.False(t, other, "the marker is per account")

	server.FastForward(2 * time.Minute)
	stopped, err = cache.IsOpenAICacheGuardAccountStopped(ctx, 1123)
	require.NoError(t, err)
	require.False(t, stopped, "the marker expires by TTL")
}

func TestOpenAICacheGuardV2Cache_InvalidInput(t *testing.T) {
	cache, _ := newOpenAICacheGuardTestStore(t)
	ctx := context.Background()

	warm, counted, err := cache.RecordOpenAICacheGuardAccountSample(ctx, 0, "gpt-6.2-sol", "s1", 10_000, 9_000, openAICacheGuardV2TestNow, 600, 20, 800, 3600, 3600, 3600, 3600)
	require.NoError(t, err)
	require.False(t, warm)
	require.False(t, counted)

	warm, counted, err = cache.RecordOpenAICacheGuardAccountSample(ctx, 1123, "gpt-6.2-sol", "", 10_000, 9_000, openAICacheGuardV2TestNow, 600, 20, 800, 3600, 3600, 3600, 3600)
	require.NoError(t, err)
	require.False(t, warm)
	require.False(t, counted)

	snapshot, err := cache.GetOpenAICacheGuardAccountWindow(ctx, 0, openAICacheGuardV2TestNow, 3600, 3600)
	require.NoError(t, err)
	require.Zero(t, snapshot.Samples)
}
