package repository

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

func newOpenAICacheGuardTestStore(t *testing.T) (*tempUnschedCache, *miniredis.Miniredis) {
	t.Helper()
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	cache, ok := NewTempUnschedCache(client).(*tempUnschedCache)
	require.True(t, ok)
	return cache, server
}

func TestOpenAICacheGuardCache_Config(t *testing.T) {
	cache, _ := newOpenAICacheGuardTestStore(t)
	ctx := context.Background()

	raw, err := cache.GetOpenAICacheGuardConfig(ctx)
	require.NoError(t, err)
	require.Empty(t, raw)

	require.NoError(t, cache.rdb.Set(ctx, openAICacheGuardConfigKey, `{"enabled":true}`, 0).Err())
	raw, err = cache.GetOpenAICacheGuardConfig(ctx)
	require.NoError(t, err)
	require.Equal(t, `{"enabled":true}`, raw)
}

func TestOpenAICacheGuardCache_SessionCumulativeAndCap(t *testing.T) {
	cache, _ := newOpenAICacheGuardTestStore(t)
	ctx := context.Background()

	for i := 1; i <= 10; i++ {
		snapshot, err := cache.RecordOpenAICacheGuardSessionRequest(ctx, 1044, "gpt-6.2-sol", "session-a", 10_000, 7_900, 10, 3600)
		require.NoError(t, err)
		require.Equal(t, i, snapshot.Count)
		require.Equal(t, int64(i*10_000), snapshot.PromptTokens)
		require.Equal(t, int64(i*7_900), snapshot.CacheReadTokens)
	}

	// Once the session has reached max_requests, later requests do not change totals.
	snapshot, err := cache.RecordOpenAICacheGuardSessionRequest(ctx, 1044, "gpt-6.2-sol", "session-a", 10_000, 0, 10, 3600)
	require.NoError(t, err)
	require.Equal(t, 11, snapshot.Count)
	require.Zero(t, snapshot.PromptTokens)
	require.Zero(t, snapshot.CacheReadTokens)
}

func TestOpenAICacheGuardCache_SessionIsolationAndTTL(t *testing.T) {
	cache, server := newOpenAICacheGuardTestStore(t)
	ctx := context.Background()

	for i := 0; i < 3; i++ {
		_, err := cache.RecordOpenAICacheGuardSessionRequest(ctx, 1044, "gpt-6.2-sol", "session-a", 10_000, 1000, 10, 60)
		require.NoError(t, err)
	}
	_, err := cache.RecordOpenAICacheGuardSessionRequest(ctx, 1044, "gpt-6.2-sol", "session-b", 10_000, 1000, 10, 60)
	require.NoError(t, err)
	_, err = cache.RecordOpenAICacheGuardSessionRequest(ctx, 1044, "gpt-6.1-sol", "session-a", 10_000, 1000, 10, 60)
	require.NoError(t, err)
	_, err = cache.RecordOpenAICacheGuardSessionRequest(ctx, 1098, "gpt-6.2-sol", "session-a", 10_000, 1000, 10, 60)
	require.NoError(t, err)

	snapshot, err := cache.RecordOpenAICacheGuardSessionRequest(ctx, 1044, "gpt-6.2-sol", "session-a", 10_000, 1000, 10, 60)
	require.NoError(t, err)
	require.Equal(t, 4, snapshot.Count, "other sessions/models/accounts must not share counts")

	server.FastForward(2 * time.Minute)
	snapshot, err = cache.RecordOpenAICacheGuardSessionRequest(ctx, 1044, "gpt-6.2-sol", "session-a", 10_000, 1000, 10, 60)
	require.NoError(t, err)
	require.Equal(t, 1, snapshot.Count, "session state expires by TTL")
}

func TestOpenAICacheGuardCache_InvalidInputAndConcurrentReachingTen(t *testing.T) {
	cache, _ := newOpenAICacheGuardTestStore(t)
	ctx := context.Background()

	snapshot, err := cache.RecordOpenAICacheGuardSessionRequest(ctx, 0, "gpt-6.2-sol", "session-a", 10_000, 1000, 10, 3600)
	require.NoError(t, err)
	require.Zero(t, snapshot.Count)
	snapshot, err = cache.RecordOpenAICacheGuardSessionRequest(ctx, 1044, "gpt-6.2-sol", "", 10_000, 1000, 10, 3600)
	require.NoError(t, err)
	require.Zero(t, snapshot.Count)

	const n = 20
	var wg sync.WaitGroup
	results := make(chan service.OpenAICacheGuardSessionSnapshot, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			snap, recErr := cache.RecordOpenAICacheGuardSessionRequest(ctx, 1044, "gpt-6.2-sol", "session-concurrent", 10_000, 1000, 10, 3600)
			require.NoError(t, recErr)
			results <- snap
		}()
	}
	wg.Wait()
	close(results)

	atTen := 0
	for snap := range results {
		if snap.Count == 10 {
			atTen++
			require.Equal(t, int64(100_000), snap.PromptTokens)
			require.Equal(t, int64(10_000), snap.CacheReadTokens)
		}
		require.LessOrEqual(t, snap.Count, n)
	}
	require.Equal(t, 1, atTen, "exactly one request must observe the 10th-request cumulative snapshot")
}
