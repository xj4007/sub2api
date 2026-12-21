package repository

import (
	"context"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

// 模型指纹智商检测公开页的 Redis 存储（复用 tempUnschedCache 的 Redis 客户端）。
// 快照带 TTL，默认 8 天；每次上报覆盖同一个 key，历史点已内嵌在快照里。

const (
	modelIntegritySnapshotRedisKey    = "model_integrity:snapshot"
	modelIntegrityArtifactRedisPrefix = "model_integrity:artifact:"
)

// GetModelIntegritySnapshot 读取公开快照原始 JSON；不存在时返回空字符串。
func (c *tempUnschedCache) GetModelIntegritySnapshot(ctx context.Context) (string, error) {
	if c == nil || c.rdb == nil {
		return "", nil
	}
	val, err := c.rdb.Get(ctx, modelIntegritySnapshotRedisKey).Result()
	if err == redis.Nil {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(val), nil
}

// SetModelIntegritySnapshot 写入公开快照原始 JSON，带 TTL。
func (c *tempUnschedCache) SetModelIntegritySnapshot(ctx context.Context, value string, ttl time.Duration) error {
	if c == nil || c.rdb == nil {
		return nil
	}
	return c.rdb.Set(ctx, modelIntegritySnapshotRedisKey, value, ttl).Err()
}

// GetModelIntegrityArtifact 读取一张鹈鹕图 SVG；不存在时返回空字符串。
// id 由调用方（service 层）校验为小写十六进制，这里只负责拼 key。
func (c *tempUnschedCache) GetModelIntegrityArtifact(ctx context.Context, id string) (string, error) {
	if c == nil || c.rdb == nil {
		return "", nil
	}
	val, err := c.rdb.Get(ctx, modelIntegrityArtifactRedisPrefix+id).Result()
	if err == redis.Nil {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return val, nil
}

// SetModelIntegrityArtifact 写入一张鹈鹕图 SVG，带 TTL（默认 13 小时）。
func (c *tempUnschedCache) SetModelIntegrityArtifact(ctx context.Context, id, value string, ttl time.Duration) error {
	if c == nil || c.rdb == nil {
		return nil
	}
	return c.rdb.Set(ctx, modelIntegrityArtifactRedisPrefix+id, value, ttl).Err()
}
