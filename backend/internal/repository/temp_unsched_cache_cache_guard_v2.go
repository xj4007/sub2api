package repository

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/redis/go-redis/v9"
)

// OpenAI 缓存命中守卫 v2（账号级口径）的 Redis 载体。
//
// 键设计（全部带 openai_cache_guard:v2: 前缀，session 与模型名只以 SHA-256 短 token 出现）：
//
//	openai_cache_guard:v2:sess:<账号>:<模型token>:<会话token>   Hash{ts, acct_n}
//	openai_cache_guard:v2:acct:<账号>:<小时序号>                  Hash{n, prompt, cache, low}
//	openai_cache_guard:v2:sessions:<账号>                         ZSet(member=模型token:会话token, score=时间戳)
//	openai_cache_guard:v2:pending:<账号>                          String(首次达标的 Unix 时间)
//	openai_cache_guard:v2:eval:<账号>                             String(评估节流锁)
//
// 样本脚本原子完成：冷启动判定、会话封顶、小时桶累计、低命中计数、会话集合登记。
const (
	openAICacheGuardV2SessionPrefix  = "openai_cache_guard:v2:sess:"
	openAICacheGuardV2BucketPrefix   = "openai_cache_guard:v2:acct:"
	openAICacheGuardV2SessionsPrefix = "openai_cache_guard:v2:sessions:"
	openAICacheGuardV2PendingPrefix  = "openai_cache_guard:v2:pending:"
	openAICacheGuardV2EvalPrefix     = "openai_cache_guard:v2:eval:"
	openAICacheGuardV2StoppedPrefix  = "openai_cache_guard:v2:stopped:"
)

var openAICacheGuardV2SampleScript = redis.NewScript(`
	local session_key = KEYS[1]
	local bucket_key = KEYS[2]
	local sessions_key = KEYS[3]

	local now = tonumber(ARGV[1])
	local prompt = tonumber(ARGV[2])
	local cache = tonumber(ARGV[3])
	local idle_gap = tonumber(ARGV[4])
	local cap = tonumber(ARGV[5])
	local session_ttl = tonumber(ARGV[6])
	local bucket_ttl = tonumber(ARGV[7])
	local sessions_ttl = tonumber(ARGV[8])
	local low_permille = tonumber(ARGV[9])
	local member = ARGV[10]

	local last = redis.call('HGET', session_key, 'ts')
	local warm = 0
	if last and (now - tonumber(last)) <= idle_gap then
		warm = 1
	end
	redis.call('HSET', session_key, 'ts', now)
	redis.call('EXPIRE', session_key, session_ttl)
	if warm == 0 then
		return {0, 0}
	end

	local counted = redis.call('HINCRBY', session_key, 'acct_n', 1)
	if counted > cap then
		return {1, 0}
	end

	redis.call('HINCRBY', bucket_key, 'n', 1)
	redis.call('HINCRBY', bucket_key, 'prompt', prompt)
	redis.call('HINCRBY', bucket_key, 'cache', cache)
	if prompt > 0 and (cache * 1000) < (prompt * low_permille) then
		redis.call('HINCRBY', bucket_key, 'low', 1)
	end
	redis.call('EXPIRE', bucket_key, bucket_ttl)
	redis.call('ZADD', sessions_key, now, member)
	redis.call('EXPIRE', sessions_key, sessions_ttl)
	return {1, 1}
`)

func openAICacheGuardV2SessionKey(accountID int64, modelKey, sessionID string) string {
	return fmt.Sprintf("%s%d:%s:%s", openAICacheGuardV2SessionPrefix, accountID, openAITextGuardModelToken(modelKey), openAICacheGuardSessionToken(sessionID))
}

func openAICacheGuardV2BucketKey(accountID, bucketIndex int64) string {
	return fmt.Sprintf("%s%d:%d", openAICacheGuardV2BucketPrefix, accountID, bucketIndex)
}

func openAICacheGuardV2SessionsKey(accountID int64) string {
	return fmt.Sprintf("%s%d", openAICacheGuardV2SessionsPrefix, accountID)
}

func openAICacheGuardV2PendingKey(accountID int64) string {
	return fmt.Sprintf("%s%d", openAICacheGuardV2PendingPrefix, accountID)
}

func openAICacheGuardV2EvalKey(accountID int64) string {
	return fmt.Sprintf("%s%d", openAICacheGuardV2EvalPrefix, accountID)
}

func openAICacheGuardV2StoppedKey(accountID int64) string {
	return fmt.Sprintf("%s%d", openAICacheGuardV2StoppedPrefix, accountID)
}

// RecordOpenAICacheGuardAccountSample 记录一笔账号级样本。
// warm 表示本次不是冷启动；counted 表示本次是否计入账号窗口。
func (c *tempUnschedCache) RecordOpenAICacheGuardAccountSample(
	ctx context.Context,
	accountID int64,
	modelKey, sessionID string,
	promptTokens, cacheReadTokens, nowUnix int64,
	idleGapSeconds, sessionCap, lowPermille, sessionTTLSeconds, bucketTTLSeconds, sessionsTTLSeconds, bucketSeconds int,
) (bool, bool, error) {
	modelKey = strings.TrimSpace(modelKey)
	sessionID = strings.TrimSpace(sessionID)
	if accountID <= 0 || modelKey == "" || sessionID == "" || bucketSeconds <= 0 {
		return false, false, nil
	}
	if promptTokens < 0 {
		promptTokens = 0
	}
	if cacheReadTokens < 0 {
		cacheReadTokens = 0
	}
	if sessionCap < 1 {
		sessionCap = 1
	}
	if sessionTTLSeconds < 60 {
		sessionTTLSeconds = 60
	}
	if bucketTTLSeconds < 60 {
		bucketTTLSeconds = 60
	}
	if sessionsTTLSeconds < 60 {
		sessionsTTLSeconds = 60
	}

	member := openAITextGuardModelToken(modelKey) + ":" + openAICacheGuardSessionToken(sessionID)
	result, err := openAICacheGuardV2SampleScript.Run(
		ctx,
		c.rdb,
		[]string{
			openAICacheGuardV2SessionKey(accountID, modelKey, sessionID),
			openAICacheGuardV2BucketKey(accountID, nowUnix/int64(bucketSeconds)),
			openAICacheGuardV2SessionsKey(accountID),
		},
		nowUnix,
		promptTokens,
		cacheReadTokens,
		idleGapSeconds,
		sessionCap,
		sessionTTLSeconds,
		bucketTTLSeconds,
		sessionsTTLSeconds,
		lowPermille,
		member,
	).Slice()
	if err != nil {
		return false, false, fmt.Errorf("record OpenAI cache guard account sample: %w", err)
	}
	if len(result) != 2 {
		return false, false, fmt.Errorf("record OpenAI cache guard account sample: unexpected result length %d", len(result))
	}
	warm, okWarm := result[0].(int64)
	counted, okCounted := result[1].(int64)
	if !okWarm || !okCounted {
		return false, false, fmt.Errorf("record OpenAI cache guard account sample: unexpected result types %T/%T", result[0], result[1])
	}
	return warm == 1, counted == 1, nil
}

// GetOpenAICacheGuardAccountWindow 汇总账号窗口内的小时桶，并返回窗口内的会话数。
// 最老的一个小时桶可能多包含至多 bucket_seconds 的样本。
func (c *tempUnschedCache) GetOpenAICacheGuardAccountWindow(
	ctx context.Context,
	accountID, nowUnix int64,
	windowSeconds, bucketSeconds int,
) (service.OpenAICacheGuardAccountSnapshot, error) {
	var out service.OpenAICacheGuardAccountSnapshot
	if accountID <= 0 || windowSeconds <= 0 || bucketSeconds <= 0 {
		return out, nil
	}
	endIdx := nowUnix / int64(bucketSeconds)
	startIdx := (nowUnix - int64(windowSeconds)) / int64(bucketSeconds)
	if startIdx < 0 {
		startIdx = 0
	}
	if endIdx < startIdx {
		return out, nil
	}

	pipe := c.rdb.Pipeline()
	buckets := make([]*redis.MapStringStringCmd, 0, endIdx-startIdx+1)
	for i := startIdx; i <= endIdx; i++ {
		buckets = append(buckets, pipe.HGetAll(ctx, openAICacheGuardV2BucketKey(accountID, i)))
	}
	sessionsKey := openAICacheGuardV2SessionsKey(accountID)
	cutoff := strconv.FormatInt(nowUnix-int64(windowSeconds), 10)
	pipe.ZRemRangeByScore(ctx, sessionsKey, "-inf", cutoff)
	sessions := pipe.ZCard(ctx, sessionsKey)
	if _, err := pipe.Exec(ctx); err != nil && err != redis.Nil {
		return out, fmt.Errorf("read OpenAI cache guard account window: %w", err)
	}

	for _, cmd := range buckets {
		values, err := cmd.Result()
		if err != nil {
			return out, fmt.Errorf("read OpenAI cache guard account bucket: %w", err)
		}
		out.Samples += int(parseOpenAICacheGuardInt(values["n"]))
		out.PromptTokens += parseOpenAICacheGuardInt(values["prompt"])
		out.CacheReadTokens += parseOpenAICacheGuardInt(values["cache"])
		out.LowHitSamples += int(parseOpenAICacheGuardInt(values["low"]))
	}
	sessionCount, err := sessions.Result()
	if err != nil {
		return out, fmt.Errorf("read OpenAI cache guard account sessions: %w", err)
	}
	out.Sessions = int(sessionCount)
	return out, nil
}

// ResetOpenAICacheGuardAccountWindow 删除窗口内的小时桶与会话集合。
// 会话级的封顶计数（openai_cache_guard:v2:sess:*）不随之清空：会话通常很短，
// 保留计数只会让判定更保守。
func (c *tempUnschedCache) ResetOpenAICacheGuardAccountWindow(
	ctx context.Context,
	accountID, nowUnix int64,
	windowSeconds, bucketSeconds int,
) error {
	if accountID <= 0 || windowSeconds <= 0 || bucketSeconds <= 0 {
		return nil
	}
	endIdx := nowUnix / int64(bucketSeconds)
	startIdx := (nowUnix - int64(windowSeconds)) / int64(bucketSeconds)
	if startIdx < 0 {
		startIdx = 0
	}
	if endIdx < startIdx {
		return nil
	}
	keys := make([]string, 0, endIdx-startIdx+2)
	for i := startIdx; i <= endIdx; i++ {
		keys = append(keys, openAICacheGuardV2BucketKey(accountID, i))
	}
	keys = append(keys, openAICacheGuardV2SessionsKey(accountID))
	if err := c.rdb.Del(ctx, keys...).Err(); err != nil {
		return fmt.Errorf("reset OpenAI cache guard account window: %w", err)
	}
	return nil
}

func parseOpenAICacheGuardInt(raw string) int64 {
	if raw == "" {
		return 0
	}
	value, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil {
		return 0
	}
	return value
}

func (c *tempUnschedCache) GetOpenAICacheGuardAccountPending(ctx context.Context, accountID int64) (int64, bool, error) {
	if accountID <= 0 {
		return 0, false, nil
	}
	raw, err := c.rdb.Get(ctx, openAICacheGuardV2PendingKey(accountID)).Result()
	if err == redis.Nil {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("read OpenAI cache guard pending: %w", err)
	}
	at, parseErr := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if parseErr != nil {
		return 0, false, nil
	}
	return at, true, nil
}

func (c *tempUnschedCache) SetOpenAICacheGuardAccountPending(ctx context.Context, accountID, atUnix int64, ttlSeconds int) error {
	if accountID <= 0 {
		return nil
	}
	if ttlSeconds < 60 {
		ttlSeconds = 60
	}
	if err := c.rdb.Set(ctx, openAICacheGuardV2PendingKey(accountID), atUnix, time.Duration(ttlSeconds)*time.Second).Err(); err != nil {
		return fmt.Errorf("set OpenAI cache guard pending: %w", err)
	}
	return nil
}

func (c *tempUnschedCache) DeleteOpenAICacheGuardAccountPending(ctx context.Context, accountID int64) error {
	if accountID <= 0 {
		return nil
	}
	if err := c.rdb.Del(ctx, openAICacheGuardV2PendingKey(accountID)).Err(); err != nil {
		return fmt.Errorf("delete OpenAI cache guard pending: %w", err)
	}
	return nil
}

func (c *tempUnschedCache) TryAcquireOpenAICacheGuardAccountEval(ctx context.Context, accountID int64, ttlSeconds int) (bool, error) {
	if accountID <= 0 {
		return false, nil
	}
	if ttlSeconds < 1 {
		ttlSeconds = 1
	}
	acquired, err := c.rdb.SetNX(ctx, openAICacheGuardV2EvalKey(accountID), "1", time.Duration(ttlSeconds)*time.Second).Result()
	if err != nil {
		return false, fmt.Errorf("acquire OpenAI cache guard eval lock: %w", err)
	}
	return acquired, nil
}

func (c *tempUnschedCache) SetOpenAICacheGuardAccountStopped(ctx context.Context, accountID int64, ttlSeconds int) error {
	if accountID <= 0 {
		return nil
	}
	if ttlSeconds < 1 {
		ttlSeconds = 1
	}
	if err := c.rdb.Set(ctx, openAICacheGuardV2StoppedKey(accountID), "1", time.Duration(ttlSeconds)*time.Second).Err(); err != nil {
		return fmt.Errorf("set OpenAI cache guard stopped marker: %w", err)
	}
	return nil
}

func (c *tempUnschedCache) IsOpenAICacheGuardAccountStopped(ctx context.Context, accountID int64) (bool, error) {
	if accountID <= 0 {
		return false, nil
	}
	count, err := c.rdb.Exists(ctx, openAICacheGuardV2StoppedKey(accountID)).Result()
	if err != nil {
		return false, fmt.Errorf("read OpenAI cache guard stopped marker: %w", err)
	}
	return count > 0, nil
}

// Ensure the v2 guard cache interface stays satisfied at compile time.
var _ service.OpenAICacheGuardAccountCache = (*tempUnschedCache)(nil)