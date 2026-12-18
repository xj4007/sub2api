package repository

import (
	"context"
	"testing"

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
