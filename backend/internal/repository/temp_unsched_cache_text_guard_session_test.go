package repository

import (
	"context"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

func newOpenAITextGuardSessionTestCache(t *testing.T) (service.OpenAITextGuardSessionStreakCache, *miniredis.Miniredis) {
	t.Helper()
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	store, ok := NewTempUnschedCache(client).(service.OpenAITextGuardSessionStreakCache)
	require.True(t, ok)
	return store, server
}

func TestOpenAITextGuardSessionStreak_IncrementsAndResets(t *testing.T) {
	store, _ := newOpenAITextGuardSessionTestCache(t)
	ctx := context.Background()

	for i := 1; i <= 3; i++ {
		streak, err := store.RecordOpenAITextGuardSessionStreak(ctx, 1122, "gpt-6.3-astra", "sess-a", true, 900)
		require.NoError(t, err)
		require.Equal(t, i, streak)
	}

	streak, err := store.RecordOpenAITextGuardSessionStreak(ctx, 1122, "gpt-6.3-astra", "sess-a", false, 900)
	require.NoError(t, err)
	require.Equal(t, 0, streak, "快样本应清零连续计数")

	streak, err = store.RecordOpenAITextGuardSessionStreak(ctx, 1122, "gpt-6.3-astra", "sess-a", true, 900)
	require.NoError(t, err)
	require.Equal(t, 1, streak, "清零后重新从 1 开始")
}

func TestOpenAITextGuardSessionStreak_IsolatedByAccountModelAndSession(t *testing.T) {
	store, _ := newOpenAITextGuardSessionTestCache(t)
	ctx := context.Background()

	_, err := store.RecordOpenAITextGuardSessionStreak(ctx, 1122, "gpt-6.3-astra", "sess-a", true, 900)
	require.NoError(t, err)
	_, err = store.RecordOpenAITextGuardSessionStreak(ctx, 1122, "gpt-6.3-astra", "sess-a", true, 900)
	require.NoError(t, err)

	otherSession, err := store.RecordOpenAITextGuardSessionStreak(ctx, 1122, "gpt-6.3-astra", "sess-b", true, 900)
	require.NoError(t, err)
	require.Equal(t, 1, otherSession, "不同会话互不影响")

	otherModel, err := store.RecordOpenAITextGuardSessionStreak(ctx, 1122, "gpt-6.2-sol", "sess-a", true, 900)
	require.NoError(t, err)
	require.Equal(t, 1, otherModel, "不同模型互不影响")

	otherAccount, err := store.RecordOpenAITextGuardSessionStreak(ctx, 1102, "gpt-6.3-astra", "sess-a", true, 900)
	require.NoError(t, err)
	require.Equal(t, 1, otherAccount, "不同账号互不影响")

	same, err := store.RecordOpenAITextGuardSessionStreak(ctx, 1122, "gpt-6.3-astra", "sess-a", true, 900)
	require.NoError(t, err)
	require.Equal(t, 3, same)
}

func TestOpenAITextGuardSessionStreak_InvalidInputIsNoop(t *testing.T) {
	store, server := newOpenAITextGuardSessionTestCache(t)
	ctx := context.Background()

	cases := []struct {
		name       string
		accountID  int64
		modelKey   string
		sessionKey string
	}{
		{"zero account", 0, "gpt-6.3-astra", "sess-a"},
		{"empty model", 1122, "  ", "sess-a"},
		{"empty session", 1122, "gpt-6.3-astra", "  "},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			streak, err := store.RecordOpenAITextGuardSessionStreak(ctx, tc.accountID, tc.modelKey, tc.sessionKey, true, 900)
			require.NoError(t, err)
			require.Equal(t, 0, streak)
		})
	}
	require.Empty(t, server.Keys(), "无效入参不应写任何键")
}

func TestOpenAITextGuardSessionStreak_RefreshesTTLAndKeyIsHashed(t *testing.T) {
	store, server := newOpenAITextGuardSessionTestCache(t)
	ctx := context.Background()

	_, err := store.RecordOpenAITextGuardSessionStreak(ctx, 1122, "gpt-6.3-astra", "raw-session-id", true, 900)
	require.NoError(t, err)

	keys := server.Keys()
	require.Len(t, keys, 1)
	require.NotContains(t, keys[0], "raw-session-id", "会话标识必须哈希后再拼 key")
	require.Contains(t, keys[0], "openai_text_guard:sess_streak:1122:")
	require.Equal(t, 900*time.Second, server.TTL(keys[0]))

	_, err = store.RecordOpenAITextGuardSessionStreak(ctx, 1122, "gpt-6.3-astra", "raw-session-id", true, 60)
	require.NoError(t, err)
	require.Equal(t, 60*time.Second, server.TTL(keys[0]), "再次慢样本应刷新 TTL")

	_, err = store.RecordOpenAITextGuardSessionStreak(ctx, 1122, "gpt-6.3-astra", "raw-session-id", false, 60)
	require.NoError(t, err)
	require.Empty(t, server.Keys(), "快样本应删除该键")
}
