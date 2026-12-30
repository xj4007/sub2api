package repository

import (
	"context"
	"errors"
	"strconv"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

func newSmartTTFTTestCache(t *testing.T, server *miniredis.Miniredis) *tempUnschedCache {
	t.Helper()
	client := redis.NewClient(&redis.Options{Addr: server.Addr(), MaxRetries: -1})
	t.Cleanup(func() { _ = client.Close() })
	return &tempUnschedCache{rdb: client}
}

func TestSmartTTFTConfigAndBatchRead(t *testing.T) {
	ctx := context.Background()
	server := miniredis.RunT(t)
	cache := newSmartTTFTTestCache(t, server)
	config, err := cache.GetSmartTTFTConfig(ctx)
	require.NoError(t, err)
	require.Empty(t, config)
	require.NoError(t, server.Set("smart_ttft_guard:config", `{"enabled":true}`))
	config, err = cache.GetSmartTTFTConfig(ctx)
	require.NoError(t, err)
	require.Equal(t, `{"enabled":true}`, config)

	const a, b, missing = "smart_ttft_guard:v1:a", "smart_ttft_guard:v1:b", "smart_ttft_guard:v1:missing"
	require.NoError(t, server.Set(a, "one"))
	require.NoError(t, server.Set(b, ""))
	before := server.CommandCount()
	values, err := cache.ReadSmartTTFT(ctx, []string{b, missing, a, a})
	require.NoError(t, err)
	require.Equal(t, map[string]string{a: "one", b: ""}, values)
	require.Equal(t, before+1, server.CommandCount())
	values, err = cache.ReadSmartTTFT(ctx, nil)
	require.NoError(t, err)
	require.Empty(t, values)
	require.Equal(t, before+1, server.CommandCount())
}

func TestSmartTTFTUpdateSubsetAndExpiry(t *testing.T) {
	ctx := context.Background()
	server := miniredis.RunT(t)
	cache := newSmartTTFTTestCache(t, server)
	const a, b, c = smartTTFTKeyPrefix + "a", smartTTFTKeyPrefix + "b", smartTTFTKeyPrefix + "c"
	keys := []string{a, b, c}
	require.NoError(t, cache.rdb.Set(ctx, a, "old", time.Minute).Err())
	require.NoError(t, cache.rdb.Set(ctx, b, "unchanged", 5*time.Second).Err())
	err := cache.UpdateSmartTTFT(ctx, keys, func(cur map[string]string) (map[string]string, error) {
		require.Equal(t, map[string]string{a: "old", b: "unchanged"}, cur)
		return map[string]string{a: "new", c: ""}, nil
	}, 1500*time.Millisecond)
	require.NoError(t, err)
	require.Equal(t, 1500*time.Millisecond, server.TTL(a))
	require.Equal(t, 1500*time.Millisecond, server.TTL(c))
	require.Equal(t, 5*time.Second, server.TTL(b))
	server.FastForward(time.Second)
	err = cache.UpdateSmartTTFT(ctx, keys, func(cur map[string]string) (map[string]string, error) {
		require.Equal(t, map[string]string{a: "new", b: "unchanged", c: ""}, cur)
		cur[a] = "not returned"
		return map[string]string{}, nil
	}, time.Minute)
	require.NoError(t, err)
	require.Equal(t, "new", cache.rdb.Get(ctx, a).Val())
	server.FastForward(500 * time.Millisecond)
	values, err := cache.ReadSmartTTFT(ctx, keys)
	require.NoError(t, err)
	require.Equal(t, map[string]string{b: "unchanged"}, values)
	require.Equal(t, 3500*time.Millisecond, server.TTL(b))
}

func TestSmartTTFTConcurrentCASAcrossInstances(t *testing.T) {
	server := miniredis.RunT(t)
	first, second := newSmartTTFTTestCache(t, server), newSmartTTFTTestCache(t, server)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	const counter, mirror = smartTTFTKeyPrefix + "counter", smartTTFTKeyPrefix + "mirror"
	keys := []string{counter, mirror}
	// 两个独立客户端在写入前均读取同一版本，强制其中一个 EXEC 冲突。
	ready := make(chan struct{}, 2)
	release := make(chan struct{})
	results := make(chan error, 2)
	for _, cache := range []*tempUnschedCache{first, second} {
		go func() {
			firstRead := true
			results <- cache.UpdateSmartTTFT(ctx, keys, func(cur map[string]string) (map[string]string, error) {
				if firstRead {
					firstRead = false
					ready <- struct{}{}
					select {
					case <-release:
					case <-ctx.Done():
						return nil, ctx.Err()
					}
				}
				if cur[counter] != cur[mirror] {
					return nil, errors.New("inconsistent read")
				}
				n := 0
				if value, ok := cur[counter]; ok {
					var err error
					n, err = strconv.Atoi(value)
					if err != nil {
						return nil, err
					}
				}
				value := strconv.Itoa(n + 1)
				return map[string]string{counter: value, mirror: value}, nil
			}, time.Minute)
		}()
	}
	for range 2 {
		select {
		case <-ready:
		case err := <-results:
			t.Fatalf("update ended before both reads: %v", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	close(release)
	for range 2 {
		require.NoError(t, <-results)
	}
	values, err := first.ReadSmartTTFT(ctx, keys)
	require.NoError(t, err)
	require.Equal(t, map[string]string{counter: "2", mirror: "2"}, values)
}

func TestSmartTTFTRetryLimitWatchesReadOnlyKeys(t *testing.T) {
	ctx := context.Background()
	server := miniredis.RunT(t)
	cache, other := newSmartTTFTTestCache(t, server), newSmartTTFTTestCache(t, server)
	const source, target = smartTTFTKeyPrefix + "source", smartTTFTKeyPrefix + "target"
	var calls int
	err := cache.UpdateSmartTTFT(ctx, []string{source, target}, func(cur map[string]string) (map[string]string, error) {
		calls++
		if calls > 1 {
			require.Equal(t, strconv.Itoa(calls-1), cur[source])
		}
		require.NoError(t, other.rdb.Incr(ctx, source).Err())
		return map[string]string{target: "stale"}, nil
	}, time.Minute)
	require.ErrorIs(t, err, redis.TxFailedErr)
	require.Equal(t, smartTTFTMaxAttempts, calls)
	require.False(t, server.Exists(target))
}

func TestSmartTTFTValidationAndErrors(t *testing.T) {
	ctx := context.Background()
	server := miniredis.RunT(t)
	cache := newSmartTTFTTestCache(t, server)
	const key = smartTTFTKeyPrefix + "state"
	require.NoError(t, server.Set(key, "old"))
	require.NoError(t, server.Set(smartTTFTConfigKey, "read-only"))
	never := func(map[string]string) (map[string]string, error) {
		t.Fatal("invalid update called change")
		return nil, nil
	}
	for _, invalid := range []string{"", smartTTFTKeyPrefix, smartTTFTConfigKey, "smart_ttft_guard:v10:state", "other:state"} {
		keys := []string{key, invalid}
		_, err := cache.ReadSmartTTFT(ctx, keys)
		require.Error(t, err)
		require.Error(t, cache.UpdateSmartTTFT(ctx, keys, never, time.Minute))
	}
	for _, invalid := range []string{smartTTFTConfigKey, smartTTFTKeyPrefix + "unwatched"} {
		err := cache.UpdateSmartTTFT(ctx, []string{key}, func(cur map[string]string) (map[string]string, error) {
			cur[key], cur[invalid] = "new", "forbidden"
			return cur, nil
		}, time.Minute)
		require.Error(t, err)
	}
	keys := []string{key}
	require.Error(t, cache.UpdateSmartTTFT(ctx, nil, never, time.Minute))
	require.Error(t, cache.UpdateSmartTTFT(ctx, keys, nil, time.Minute))
	require.Error(t, cache.UpdateSmartTTFT(ctx, keys, never, 0))
	require.Error(t, cache.UpdateSmartTTFT(ctx, keys, never, -time.Second))
	for _, want := range []error{errors.New("callback failed"), redis.TxFailedErr} {
		calls := 0
		err := cache.UpdateSmartTTFT(ctx, keys, func(map[string]string) (map[string]string, error) {
			calls++
			return map[string]string{key: "new"}, want
		}, time.Minute)
		require.ErrorIs(t, err, want)
		require.Equal(t, 1, calls)
	}
	require.Equal(t, "old", cache.rdb.Get(ctx, key).Val())
	require.Equal(t, "read-only", cache.rdb.Get(ctx, smartTTFTConfigKey).Val())
	require.ElementsMatch(t, []string{key, smartTTFTConfigKey}, server.Keys())
	server.SetError("ERR unavailable")
	_, err := cache.GetSmartTTFTConfig(ctx)
	require.ErrorContains(t, err, "unavailable")
	_, err = cache.ReadSmartTTFT(ctx, keys)
	require.ErrorContains(t, err, "unavailable")
	require.ErrorContains(t, cache.UpdateSmartTTFT(ctx, keys, never, time.Minute), "unavailable")
}

func TestSmartTTFTCancellation(t *testing.T) {
	server := miniredis.RunT(t)
	cache := newSmartTTFTTestCache(t, server)
	const key = smartTTFTKeyPrefix + "state"
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	calls := 0
	change := func(map[string]string) (map[string]string, error) {
		calls++
		cancel()
		return map[string]string{key: "cancelled"}, nil
	}
	require.ErrorIs(t, cache.UpdateSmartTTFT(ctx, []string{key}, change, time.Minute), context.Canceled)
	require.ErrorIs(t, cache.UpdateSmartTTFT(ctx, []string{key}, change, time.Minute), context.Canceled)
	_, err := cache.ReadSmartTTFT(ctx, []string{key})
	require.ErrorIs(t, err, context.Canceled)
	_, err = cache.GetSmartTTFTConfig(ctx)
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, 1, calls)
	require.False(t, server.Exists(key))
}
