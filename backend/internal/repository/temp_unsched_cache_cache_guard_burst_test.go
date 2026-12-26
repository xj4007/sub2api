package repository

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

func newOpenAICacheGuardBurstTestStore(t *testing.T) (*tempUnschedCache, *miniredis.Miniredis) {
	t.Helper()
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	cache, ok := NewTempUnschedCache(client).(*tempUnschedCache)
	require.True(t, ok)
	return cache, server
}

func TestOpenAICacheGuardBurstCache_ColdThenWarmRunAndResetAtThreshold(t *testing.T) {
	cache, _ := newOpenAICacheGuardBurstTestStore(t)
	ctx := context.Background()
	const now = int64(1_800_000_000)

	warm, run, err := cache.RecordOpenAICacheGuardBurstTurn(ctx, 1142, "gpt-6.2-astra", "s1", true, now, 600, 3, 3600)
	require.NoError(t, err)
	require.False(t, warm, "first turn of a session is cold")
	require.Zero(t, run)

	for i := 1; i <= 2; i++ {
		warm, run, err = cache.RecordOpenAICacheGuardBurstTurn(ctx, 1142, "gpt-6.2-astra", "s1", true, now+int64(i), 600, 3, 3600)
		require.NoError(t, err)
		require.True(t, warm)
		require.Equal(t, i, run)
	}

	// 第三轮达到阈值：返回 3 并在脚本内归零，下一轮重新从 1 开始。
	warm, run, err = cache.RecordOpenAICacheGuardBurstTurn(ctx, 1142, "gpt-6.2-astra", "s1", true, now+3, 600, 3, 3600)
	require.NoError(t, err)
	require.True(t, warm)
	require.Equal(t, 3, run)

	warm, run, err = cache.RecordOpenAICacheGuardBurstTurn(ctx, 1142, "gpt-6.2-astra", "s1", true, now+4, 600, 3, 3600)
	require.NoError(t, err)
	require.True(t, warm)
	require.Equal(t, 1, run, "run must restart after reaching the threshold")
}

func TestOpenAICacheGuardBurstCache_NonQualifyingAndIdleGapResetRun(t *testing.T) {
	cache, _ := newOpenAICacheGuardBurstTestStore(t)
	ctx := context.Background()
	const now = int64(1_800_000_000)

	_, _, err := cache.RecordOpenAICacheGuardBurstTurn(ctx, 1142, "m", "s1", true, now, 600, 10, 3600)
	require.NoError(t, err)
	_, run, err := cache.RecordOpenAICacheGuardBurstTurn(ctx, 1142, "m", "s1", true, now+1, 600, 10, 3600)
	require.NoError(t, err)
	require.Equal(t, 1, run)

	// 不异常的一轮把连续计数清零。
	warm, run, err := cache.RecordOpenAICacheGuardBurstTurn(ctx, 1142, "m", "s1", false, now+2, 600, 10, 3600)
	require.NoError(t, err)
	require.True(t, warm)
	require.Zero(t, run)
	_, run, err = cache.RecordOpenAICacheGuardBurstTurn(ctx, 1142, "m", "s1", true, now+3, 600, 10, 3600)
	require.NoError(t, err)
	require.Equal(t, 1, run)

	// 空闲超过 idle_gap 的第一轮按冷启动处理。
	warm, run, err = cache.RecordOpenAICacheGuardBurstTurn(ctx, 1142, "m", "s1", true, now+3+601, 600, 10, 3600)
	require.NoError(t, err)
	require.False(t, warm)
	require.Zero(t, run)
}

func TestOpenAICacheGuardBurstCache_IsolationAndTTL(t *testing.T) {
	cache, server := newOpenAICacheGuardBurstTestStore(t)
	ctx := context.Background()
	const now = int64(1_800_000_000)

	_, _, err := cache.RecordOpenAICacheGuardBurstTurn(ctx, 1142, "m", "s1", true, now, 600, 10, 60)
	require.NoError(t, err)
	_, run, err := cache.RecordOpenAICacheGuardBurstTurn(ctx, 1142, "m", "s1", true, now+1, 600, 10, 60)
	require.NoError(t, err)
	require.Equal(t, 1, run)

	// 其他账号 / 模型 / 会话互不影响。
	for _, args := range []struct {
		account int64
		model   string
		session string
	}{{1140, "m", "s1"}, {1142, "other", "s1"}, {1142, "m", "s2"}} {
		_, otherRun, otherErr := cache.RecordOpenAICacheGuardBurstTurn(ctx, args.account, args.model, args.session, true, now+1, 600, 10, 60)
		require.NoError(t, otherErr)
		require.Zero(t, otherRun, "other keys must start cold")
	}

	server.FastForward(2 * time.Minute)
	warm, run, err := cache.RecordOpenAICacheGuardBurstTurn(ctx, 1142, "m", "s1", true, now+120, 600, 10, 60)
	require.NoError(t, err)
	require.False(t, warm, "session state expires by TTL")
	require.Zero(t, run)
}

func TestOpenAICacheGuardBurstCache_PauseMarker(t *testing.T) {
	cache, server := newOpenAICacheGuardBurstTestStore(t)
	ctx := context.Background()

	acquired, err := cache.TryAcquireOpenAICacheGuardBurstPause(ctx, 1142, 1800)
	require.NoError(t, err)
	require.True(t, acquired)

	acquired, err = cache.TryAcquireOpenAICacheGuardBurstPause(ctx, 1142, 1800)
	require.NoError(t, err)
	require.False(t, acquired, "a second acquire during the pause must fail")

	acquired, err = cache.TryAcquireOpenAICacheGuardBurstPause(ctx, 1140, 1800)
	require.NoError(t, err)
	require.True(t, acquired, "marker is per account")

	require.NoError(t, cache.DeleteOpenAICacheGuardBurstPause(ctx, 1142))
	acquired, err = cache.TryAcquireOpenAICacheGuardBurstPause(ctx, 1142, 1800)
	require.NoError(t, err)
	require.True(t, acquired, "delete releases the marker")

	server.FastForward(31 * time.Minute)
	acquired, err = cache.TryAcquireOpenAICacheGuardBurstPause(ctx, 1142, 1800)
	require.NoError(t, err)
	require.True(t, acquired, "marker expires with the pause")

	acquired, err = cache.TryAcquireOpenAICacheGuardBurstPause(ctx, 0, 1800)
	require.NoError(t, err)
	require.False(t, acquired)
}

func TestOpenAICacheGuardBurstCache_ConcurrentTurnsAreAtomic(t *testing.T) {
	cache, _ := newOpenAICacheGuardBurstTestStore(t)
	ctx := context.Background()
	const now = int64(1_800_000_000)

	_, _, err := cache.RecordOpenAICacheGuardBurstTurn(ctx, 1142, "m", "s1", true, now, 600, 100, 3600)
	require.NoError(t, err)

	const n = 20
	var wg sync.WaitGroup
	results := make(chan int, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, run, runErr := cache.RecordOpenAICacheGuardBurstTurn(ctx, 1142, "m", "s1", true, now+1, 600, 100, 3600)
			require.NoError(t, runErr)
			results <- run
		}()
	}
	wg.Wait()
	close(results)

	seen := make(map[int]int, n)
	for run := range results {
		seen[run]++
	}
	require.Len(t, seen, n, "every concurrent turn must observe a distinct run value")
	for i := 1; i <= n; i++ {
		require.Equal(t, 1, seen[i], "run %d must be observed exactly once", i)
	}
}
