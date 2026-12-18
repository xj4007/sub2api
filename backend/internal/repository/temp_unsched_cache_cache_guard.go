package repository

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/redis/go-redis/v9"
)

// OpenAI 缓存命中守卫（service/openai_cache_guard.go）的 Redis 载体。
//
// 通过「可选接口 + 类型断言」接入，零 DI 改动。键前缀 openai_cache_guard:；
// session_id 与模型名只以 SHA-256 短 token 出现在键里，避免 key 注入/超长。

const (
	openAICacheGuardConfigKey     = "openai_cache_guard:config"
	openAICacheGuardSessionPrefix = "openai_cache_guard:session:"
)

// 同一 (账号, 模型, session) 只累计前 max_requests 次请求；第 max_requests 次之后
// 返回当前计数（调用方只在 count == max_requests 时判定，避免重复触发/重复写库）。
// 返回 {count, promptTokens, cacheReadTokens}。
var openAICacheGuardRecordSessionScript = redis.NewScript(`
	local key = KEYS[1]
	local max_requests = tonumber(ARGV[1])
	local prompt_tokens = tonumber(ARGV[2])
	local cache_read_tokens = tonumber(ARGV[3])
	local ttl_seconds = tonumber(ARGV[4])

	local count = redis.call('HINCRBY', key, 'n', 1)
	if count > max_requests then
		return {count, 0, 0}
	end
	redis.call('HINCRBY', key, 'prompt', prompt_tokens)
	redis.call('HINCRBY', key, 'cache', cache_read_tokens)
	redis.call('EXPIRE', key, ttl_seconds)
	return {count, tonumber(redis.call('HGET', key, 'prompt')), tonumber(redis.call('HGET', key, 'cache'))}
`)

func openAICacheGuardSessionToken(sessionID string) string {
	sum := sha256.Sum256([]byte(sessionID))
	return hex.EncodeToString(sum[:8])
}

func openAICacheGuardSessionKey(accountID int64, modelKey, sessionID string) string {
	return fmt.Sprintf("%s%d:%s:%s", openAICacheGuardSessionPrefix, accountID, openAITextGuardModelToken(modelKey), openAICacheGuardSessionToken(sessionID))
}

func (c *tempUnschedCache) GetOpenAICacheGuardConfig(ctx context.Context) (string, error) {
	val, err := c.rdb.Get(ctx, openAICacheGuardConfigKey).Result()
	if err == redis.Nil {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return val, nil
}

func (c *tempUnschedCache) RecordOpenAICacheGuardSessionRequest(
	ctx context.Context,
	accountID int64,
	modelKey, sessionID string,
	promptTokens, cacheReadTokens int64,
	maxRequests, ttlSeconds int,
) (service.OpenAICacheGuardSessionSnapshot, error) {
	var out service.OpenAICacheGuardSessionSnapshot
	modelKey = strings.TrimSpace(modelKey)
	sessionID = strings.TrimSpace(sessionID)
	if accountID <= 0 || modelKey == "" || sessionID == "" {
		return out, nil
	}
	if promptTokens < 0 {
		promptTokens = 0
	}
	if cacheReadTokens < 0 {
		cacheReadTokens = 0
	}
	if maxRequests < 1 {
		maxRequests = 1
	}
	if ttlSeconds < 1 {
		ttlSeconds = 1
	}
	key := openAICacheGuardSessionKey(accountID, modelKey, sessionID)
	result, err := openAICacheGuardRecordSessionScript.Run(
		ctx,
		c.rdb,
		[]string{key},
		maxRequests,
		strconv.FormatInt(promptTokens, 10),
		strconv.FormatInt(cacheReadTokens, 10),
		ttlSeconds,
	).Slice()
	if err != nil {
		return out, fmt.Errorf("record OpenAI cache guard session: %w", err)
	}
	if len(result) != 3 {
		return out, fmt.Errorf("record OpenAI cache guard session: unexpected result length %d", len(result))
	}
	count, okCount := result[0].(int64)
	prompt, okPrompt := result[1].(int64)
	cache, okCache := result[2].(int64)
	if !okCount || !okPrompt || !okCache {
		return out, fmt.Errorf("record OpenAI cache guard session: unexpected result types %T/%T/%T", result[0], result[1], result[2])
	}
	out.Count = int(count)
	out.PromptTokens = prompt
	out.CacheReadTokens = cache
	return out, nil
}

// Ensure the guard cache interface stays satisfied at compile time.
var _ service.OpenAICacheGuardCache = (*tempUnschedCache)(nil)
