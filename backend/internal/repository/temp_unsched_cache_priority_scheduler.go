package repository

import (
	"context"
	"strconv"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

// OpenAI 严格优先级调度（service/openai_priority_scheduler.go / openai_priority_probe.go）
// 的 Redis 载体。复用既有 tempUnschedCache 的 Redis 客户端，通过可选接口 + 类型断言接入，
// 零 DI 改动；不涉及数据库结构与 migration。

const openAIPrioritySchedulerConfigKey = "openai_priority_scheduler:config"

var openAIPrioritySchedulerStickyAgeEnsureScript = redis.NewScript(`
local key = KEYS[1]
local account = ARGV[1]
local now_ms = ARGV[2]
local ttl = tonumber(ARGV[3])
local current = redis.call('GET', key)
if current then
  local sep = string.find(current, ':', 1, true)
  if sep and string.sub(current, 1, sep - 1) == account then
    redis.call('EXPIRE', key, ttl)
    return current
  end
end
local value = account .. ':' .. now_ms
redis.call('SET', key, value, 'EX', ttl)
return value
`)

func (c *tempUnschedCache) GetOpenAIPrioritySchedulerConfig(ctx context.Context) (string, error) {
	val, err := c.rdb.Get(ctx, openAIPrioritySchedulerConfigKey).Result()
	if err == redis.Nil {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return val, nil
}

// GetOpenAIPrioritySchedulerKV 读取优先级策略的临时状态值（不存在返回空串）。
func (c *tempUnschedCache) GetOpenAIPrioritySchedulerKV(ctx context.Context, key string) (string, error) {
	if c == nil || c.rdb == nil || strings.TrimSpace(key) == "" {
		return "", nil
	}
	val, err := c.rdb.Get(ctx, key).Result()
	if err == redis.Nil {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return val, nil
}

// SetOpenAIPrioritySchedulerKV 写入优先级策略的临时状态值。
func (c *tempUnschedCache) SetOpenAIPrioritySchedulerKV(ctx context.Context, key, value string, ttlSeconds int) error {
	if c == nil || c.rdb == nil || strings.TrimSpace(key) == "" {
		return nil
	}
	ttl := time.Duration(0)
	if ttlSeconds > 0 {
		ttl = time.Duration(ttlSeconds) * time.Second
	}
	return c.rdb.Set(ctx, key, value, ttl).Err()
}

// TryLockOpenAIPrioritySchedulerKey 用于多实例去重（探测锁等）；成功返回 true。
func (c *tempUnschedCache) TryLockOpenAIPrioritySchedulerKey(ctx context.Context, key string, ttlSeconds int) (bool, error) {
	if c == nil || c.rdb == nil || strings.TrimSpace(key) == "" {
		return false, nil
	}
	if ttlSeconds <= 0 {
		ttlSeconds = 30
	}
	return c.rdb.SetNX(ctx, key, "1", time.Duration(ttlSeconds)*time.Second).Result()
}

// EnsureOpenAIPrioritySchedulerStickyAge 原子记录会话首次绑定某个账号的时间；
// 同一账号重复绑定只续期不改起始时间，账号变化或缺失时重置为 nowMs。
// 返回值是该记录对应的绑定起始毫秒时间戳。
func (c *tempUnschedCache) EnsureOpenAIPrioritySchedulerStickyAge(ctx context.Context, key string, accountID int64, nowMs int64, ttlSeconds int) (int64, error) {
	if c == nil || c.rdb == nil || strings.TrimSpace(key) == "" || accountID <= 0 {
		return 0, nil
	}
	if ttlSeconds <= 0 {
		ttlSeconds = 3600
	}
	res, err := openAIPrioritySchedulerStickyAgeEnsureScript.Run(ctx, c.rdb, []string{key},
		strconv.FormatInt(accountID, 10),
		strconv.FormatInt(nowMs, 10),
		strconv.Itoa(ttlSeconds),
	).Result()
	if err != nil {
		return 0, err
	}
	raw, ok := res.(string)
	if !ok {
		return 0, nil
	}
	sep := strings.IndexByte(raw, ':')
	if sep <= 0 || sep >= len(raw)-1 {
		return 0, nil
	}
	boundAtMs, err := strconv.ParseInt(raw[sep+1:], 10, 64)
	if err != nil {
		return 0, err
	}
	return boundAtMs, nil
}

// IncrOpenAIPrioritySchedulerStats 只读统计用的计数（HINCRBY + EXPIRE，单次 pipeline）。
func (c *tempUnschedCache) IncrOpenAIPrioritySchedulerStats(ctx context.Context, key string, fields map[string]int64, ttlSeconds int) error {
	if c == nil || c.rdb == nil || strings.TrimSpace(key) == "" || len(fields) == 0 {
		return nil
	}
	pipe := c.rdb.Pipeline()
	wrote := false
	for field, delta := range fields {
		if field == "" || delta == 0 {
			continue
		}
		pipe.HIncrBy(ctx, key, field, delta)
		wrote = true
	}
	if !wrote {
		return nil
	}
	if ttlSeconds > 0 {
		pipe.Expire(ctx, key, time.Duration(ttlSeconds)*time.Second)
	}
	_, err := pipe.Exec(ctx)
	return err
}
