package repository

import (
	"context"

	"github.com/redis/go-redis/v9"
)

// OpenAI 严格优先级调度（service/openai_priority_scheduler.go）的 Redis 配置载体。
// 复用既有 tempUnschedCache 的 Redis 客户端，通过可选接口 + 类型断言接入，零 DI 改动。
const openAIPrioritySchedulerConfigKey = "openai_priority_scheduler:config"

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
