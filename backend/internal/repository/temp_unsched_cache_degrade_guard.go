package repository

import (
	"context"
	"strings"

	"github.com/redis/go-redis/v9"
)

// OpenAI 文本模型降智守卫的 Redis 配置载体（可选接口，复用 tempUnschedCache
// 的 Redis 客户端，wiring 不改）。
const openAIDegradeGuardConfigKey = "openai_degrade_guard:config"

func (c *tempUnschedCache) GetOpenAIDegradeGuardConfig(ctx context.Context) (string, error) {
	if c == nil || c.rdb == nil {
		return "", nil
	}
	val, err := c.rdb.Get(ctx, openAIDegradeGuardConfigKey).Result()
	if err == redis.Nil {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(val), nil
}
