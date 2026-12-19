package repository

import (
	"context"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

func TestOpenAIPrioritySchedulerConfigCache(t *testing.T) {
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	cache, ok := NewTempUnschedCache(client).(interface {
		GetOpenAIPrioritySchedulerConfig(ctx context.Context) (string, error)
	})
	require.True(t, ok)

	ctx := context.Background()
	raw, err := cache.GetOpenAIPrioritySchedulerConfig(ctx)
	require.NoError(t, err)
	require.Equal(t, "", raw)

	require.NoError(t, client.Set(ctx, "openai_priority_scheduler:config", `{"enabled":true}`, 0).Err())
	raw, err = cache.GetOpenAIPrioritySchedulerConfig(ctx)
	require.NoError(t, err)
	require.Equal(t, `{"enabled":true}`, raw)
}

func TestOpenAIPrioritySchedulerRedisStateHelpers(t *testing.T) {
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	cache, ok := NewTempUnschedCache(client).(interface {
		GetOpenAIPrioritySchedulerKV(ctx context.Context, key string) (string, error)
		SetOpenAIPrioritySchedulerKV(ctx context.Context, key, value string, ttlSeconds int) error
		TryLockOpenAIPrioritySchedulerKey(ctx context.Context, key string, ttlSeconds int) (bool, error)
		EnsureOpenAIPrioritySchedulerStickyAge(ctx context.Context, key string, accountID int64, nowMs int64, ttlSeconds int) (int64, error)
		IncrOpenAIPrioritySchedulerStats(ctx context.Context, key string, fields map[string]int64, ttlSeconds int) error
	})
	require.True(t, ok)
	ctx := context.Background()

	raw, err := cache.GetOpenAIPrioritySchedulerKV(ctx, "openai_priority_scheduler:probe:1:abc")
	require.NoError(t, err)
	require.Equal(t, "", raw)
	require.NoError(t, cache.SetOpenAIPrioritySchedulerKV(ctx, "openai_priority_scheduler:probe:1:abc", `{"status":"healthy"}`, 60))
	raw, err = cache.GetOpenAIPrioritySchedulerKV(ctx, "openai_priority_scheduler:probe:1:abc")
	require.NoError(t, err)
	require.Equal(t, `{"status":"healthy"}`, raw)
	require.Greater(t, server.TTL("openai_priority_scheduler:probe:1:abc"), time.Duration(0))

	// 同账号重复绑定保留首次起始时间；换账号才重置。
	ageKey := "openai_priority_scheduler:sticky_age:12:abc"
	boundAt, err := cache.EnsureOpenAIPrioritySchedulerStickyAge(ctx, ageKey, 1102, 1000, 60)
	require.NoError(t, err)
	require.Equal(t, int64(1000), boundAt)
	boundAt, err = cache.EnsureOpenAIPrioritySchedulerStickyAge(ctx, ageKey, 1102, 2000, 60)
	require.NoError(t, err)
	require.Equal(t, int64(1000), boundAt)
	boundAt, err = cache.EnsureOpenAIPrioritySchedulerStickyAge(ctx, ageKey, 1045, 3000, 60)
	require.NoError(t, err)
	require.Equal(t, int64(3000), boundAt)

	lockKey := "openai_priority_scheduler:probe_lock:1102:abc"
	locked, err := cache.TryLockOpenAIPrioritySchedulerKey(ctx, lockKey, 30)
	require.NoError(t, err)
	require.True(t, locked)
	locked, err = cache.TryLockOpenAIPrioritySchedulerKey(ctx, lockKey, 30)
	require.NoError(t, err)
	require.False(t, locked)

	statsKey := "openai_priority_scheduler:stats:12:abc:20261219"
	require.NoError(t, cache.IncrOpenAIPrioritySchedulerStats(ctx, statsKey, map[string]int64{"total": 1, "req_session_hash": 1}, 60))
	require.NoError(t, cache.IncrOpenAIPrioritySchedulerStats(ctx, statsKey, map[string]int64{"total": 1}, 60))
	values, err := client.HGetAll(ctx, statsKey).Result()
	require.NoError(t, err)
	require.Equal(t, map[string]string{"total": "2", "req_session_hash": "1"}, values)
}
