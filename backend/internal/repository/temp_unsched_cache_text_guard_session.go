package repository

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/redis/go-redis/v9"
)

// OpenAI 文本模型限流守卫的「同一会话连续慢」计数载体。
//
// 计数维度是 (账号, 模型, 会话)：同一会话在同一账号同一模型上连续 N 次首字 ≥ 阈值，
// 由 service 层判定后复用既有 trip（账号 × 模型冷却）。这里只负责原子计数与 TTL。
// 通过可选接口 service.OpenAITextGuardSessionStreakCache 接入，零 DI 改动。

const openAITextGuardSessionStreakPrefix = "openai_text_guard:sess_streak:"

// openAITextGuardSessionToken 把会话哈希再哈希成 16 位 token，防止 key 注入与超长。
func openAITextGuardSessionToken(sessionHash string) string {
	sum := sha256.Sum256([]byte(strings.ToLower(strings.TrimSpace(sessionHash))))
	return hex.EncodeToString(sum[:8])
}

func openAITextGuardSessionStreakKey(accountID int64, modelToken, sessionToken string) string {
	return fmt.Sprintf("%s%d:%s:%s", openAITextGuardSessionStreakPrefix, accountID, modelToken, sessionToken)
}

var openAITextGuardSessionStreakScript = redis.NewScript(`
	local key = KEYS[1]
	local slow = ARGV[1]
	local ttl_seconds = tonumber(ARGV[2])

	if slow == '1' then
		local n = redis.call('INCR', key)
		redis.call('EXPIRE', key, ttl_seconds)
		return n
	end
	redis.call('DEL', key)
	return 0
`)

// RecordOpenAITextGuardSessionStreak 记录一次会话样本：
// slow=true 连续计数 +1 并刷新 TTL；slow=false 清零。返回当前连续计数。
func (c *tempUnschedCache) RecordOpenAITextGuardSessionStreak(
	ctx context.Context,
	accountID int64,
	modelKey string,
	sessionHash string,
	slow bool,
	ttlSeconds int,
) (int, error) {
	if c == nil || c.rdb == nil || accountID <= 0 || strings.TrimSpace(modelKey) == "" || strings.TrimSpace(sessionHash) == "" {
		return 0, nil
	}
	if ttlSeconds < 1 {
		ttlSeconds = 1
	}
	key := openAITextGuardSessionStreakKey(accountID, openAITextGuardModelToken(modelKey), openAITextGuardSessionToken(sessionHash))
	slowArg := "0"
	if slow {
		slowArg = "1"
	}
	streak, err := openAITextGuardSessionStreakScript.Run(ctx, c.rdb, []string{key}, slowArg, ttlSeconds).Int64()
	if err != nil {
		return 0, err
	}
	return int(streak), nil
}

var _ service.OpenAITextGuardSessionStreakCache = (*tempUnschedCache)(nil)
