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

// OpenAI 缓存命中守卫 burst（service/openai_cache_guard_burst.go）的 Redis 载体。
//
// 键设计（全部带 openai_cache_guard:burst: 前缀，session 与模型名只以 SHA-256 短 token 出现）：
//
//	openai_cache_guard:burst:sess:<账号>:<模型token>:<会话token>   Hash{ts, run}
//	openai_cache_guard:burst:paused:<账号>                          String("1")，停调去重标记
//
// 单个 Lua 脚本原子完成 warm 判定、连续异常计数与达到阈值后的归零。
const (
	openAICacheGuardBurstSessionPrefix = "openai_cache_guard:burst:sess:"
	openAICacheGuardBurstPausedPrefix  = "openai_cache_guard:burst:paused:"
)

var openAICacheGuardBurstTurnScript = redis.NewScript(`
	local key = KEYS[1]
	local now = tonumber(ARGV[1])
	local qualifies = tonumber(ARGV[2])
	local idle_gap = tonumber(ARGV[3])
	local reset_at = tonumber(ARGV[4])
	local ttl_seconds = tonumber(ARGV[5])

	local last = redis.call('HGET', key, 'ts')
	local warm = 0
	if last and (now - tonumber(last)) <= idle_gap then
		warm = 1
	end
	redis.call('HSET', key, 'ts', now)
	redis.call('EXPIRE', key, ttl_seconds)
	if warm == 0 then
		redis.call('HSET', key, 'run', 0)
		return {0, 0}
	end

	local run = 0
	if qualifies == 1 then
		run = redis.call('HINCRBY', key, 'run', 1)
		if run >= reset_at then
			redis.call('HSET', key, 'run', 0)
		end
	else
		redis.call('HSET', key, 'run', 0)
	end
	return {1, run}
`)

func openAICacheGuardBurstSessionKey(accountID int64, modelKey, sessionID string) string {
	return fmt.Sprintf("%s%d:%s:%s", openAICacheGuardBurstSessionPrefix, accountID, openAITextGuardModelToken(modelKey), openAICacheGuardSessionToken(sessionID))
}

func openAICacheGuardBurstPausedKey(accountID int64) string {
	return fmt.Sprintf("%s%d", openAICacheGuardBurstPausedPrefix, accountID)
}

func (c *tempUnschedCache) RecordOpenAICacheGuardBurstTurn(
	ctx context.Context,
	accountID int64,
	modelKey, sessionID string,
	qualifies bool,
	nowUnix int64,
	idleGapSeconds, resetAtTurns, ttlSeconds int,
) (bool, int, error) {
	modelKey = strings.TrimSpace(modelKey)
	sessionID = strings.TrimSpace(sessionID)
	if accountID <= 0 || modelKey == "" || sessionID == "" {
		return false, 0, nil
	}
	if idleGapSeconds < 0 {
		idleGapSeconds = 0
	}
	if resetAtTurns < 1 {
		resetAtTurns = 1
	}
	if ttlSeconds < 60 {
		ttlSeconds = 60
	}
	qualifiesArg := 0
	if qualifies {
		qualifiesArg = 1
	}
	result, err := openAICacheGuardBurstTurnScript.Run(
		ctx,
		c.rdb,
		[]string{openAICacheGuardBurstSessionKey(accountID, modelKey, sessionID)},
		nowUnix,
		qualifiesArg,
		idleGapSeconds,
		resetAtTurns,
		ttlSeconds,
	).Slice()
	if err != nil {
		return false, 0, fmt.Errorf("record OpenAI cache guard burst turn: %w", err)
	}
	if len(result) != 2 {
		return false, 0, fmt.Errorf("record OpenAI cache guard burst turn: unexpected result length %d", len(result))
	}
	warm, okWarm := result[0].(int64)
	run, okRun := result[1].(int64)
	if !okWarm || !okRun {
		return false, 0, fmt.Errorf("record OpenAI cache guard burst turn: unexpected result types %T/%T", result[0], result[1])
	}
	return warm == 1, int(run), nil
}

func (c *tempUnschedCache) TryAcquireOpenAICacheGuardBurstPause(ctx context.Context, accountID int64, ttlSeconds int) (bool, error) {
	if accountID <= 0 {
		return false, nil
	}
	if ttlSeconds < 1 {
		ttlSeconds = 1
	}
	acquired, err := c.rdb.SetNX(ctx, openAICacheGuardBurstPausedKey(accountID), strconv.FormatInt(time.Now().Unix(), 10), time.Duration(ttlSeconds)*time.Second).Result()
	if err != nil {
		return false, fmt.Errorf("acquire OpenAI cache guard burst pause: %w", err)
	}
	return acquired, nil
}

func (c *tempUnschedCache) DeleteOpenAICacheGuardBurstPause(ctx context.Context, accountID int64) error {
	if accountID <= 0 {
		return nil
	}
	if err := c.rdb.Del(ctx, openAICacheGuardBurstPausedKey(accountID)).Err(); err != nil {
		return fmt.Errorf("delete OpenAI cache guard burst pause: %w", err)
	}
	return nil
}

// Ensure the burst cache interface stays satisfied at compile time.
var _ service.OpenAICacheGuardBurstCache = (*tempUnschedCache)(nil)
