package repository

import (
	"context"
	"errors"
	"math/rand/v2"
	"slices"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

const (
	smartTTFTConfigKey   = "smart_ttft_guard:config"
	smartTTFTKeyPrefix   = "smart_ttft_guard:v1:"
	smartTTFTMaxAttempts = 16
)

func (c *tempUnschedCache) GetSmartTTFTConfig(ctx context.Context) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	val, err := c.rdb.Get(ctx, smartTTFTConfigKey).Result()
	if err == redis.Nil {
		return "", nil
	}
	return val, err
}

func validateSmartTTFTKeys(keys []string) error {
	for _, key := range keys {
		if !strings.HasPrefix(key, smartTTFTKeyPrefix) || key == smartTTFTKeyPrefix {
			return errors.New("smart TTFT: invalid state key")
		}
	}
	return nil
}

// readSmartTTFTValues 在普通读取和 WATCH 事务中均只发一次 MGET，保留已存在的空串。
func readSmartTTFTValues(ctx context.Context, client redis.StringCmdable, keys []string) (map[string]string, error) {
	values := make(map[string]string, len(keys))
	if len(keys) == 0 {
		return values, nil
	}
	raw, err := client.MGet(ctx, keys...).Result()
	if err != nil {
		return nil, err
	}
	for i, value := range raw {
		if value == nil {
			continue
		}
		s, ok := value.(string)
		if !ok {
			return nil, errors.New("smart TTFT: unexpected MGET value type")
		}
		values[keys[i]] = s
	}
	return values, nil
}

func (c *tempUnschedCache) ReadSmartTTFT(ctx context.Context, keys []string) (map[string]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := validateSmartTTFTKeys(keys); err != nil {
		return nil, err
	}
	return readSmartTTFTValues(ctx, c.rdb, keys)
}

// UpdateSmartTTFT 监视整个读集，只写回 change 返回的子集。冲突时会重新读取并调用
// change，因此回调应无外部副作用。未返回的键不修改，也不续期。
func (c *tempUnschedCache) UpdateSmartTTFT(ctx context.Context, keys []string, change func(map[string]string) (map[string]string, error), ttl time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(keys) == 0 || change == nil || ttl <= 0 {
		return errors.New("smart TTFT: keys, change and positive TTL required")
	}
	keys = slices.Clone(keys)
	if err := validateSmartTTFTKeys(keys); err != nil {
		return err
	}
	watched := make(map[string]struct{}, len(keys))
	for _, key := range keys {
		watched[key] = struct{}{}
	}

	for attempt := range smartTTFTMaxAttempts {
		if attempt > 0 {
			// 多实例同时更新热点账号时，短暂随机退避以免反复碰撞。
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(rand.N(time.Millisecond << min(attempt-1, 3))):
			}
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		conflict := false
		err := c.rdb.Watch(ctx, func(tx *redis.Tx) error {
			current, err := readSmartTTFTValues(ctx, tx, keys)
			if err != nil {
				return err
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			updates, err := change(current)
			if err != nil {
				return err
			}
			if err := ctx.Err(); err != nil || len(updates) == 0 {
				return err
			}
			for key := range updates {
				if _, ok := watched[key]; !ok {
					return errors.New("smart TTFT: cannot write unwatched key")
				}
			}
			_, err = tx.TxPipelined(ctx, func(pipe redis.Pipeliner) error {
				for key, value := range updates {
					pipe.Set(ctx, key, value, ttl)
				}
				return ctx.Err()
			})
			conflict = errors.Is(err, redis.TxFailedErr)
			return err
		}, keys...)
		if !conflict {
			return err
		}
	}
	return redis.TxFailedErr
}
