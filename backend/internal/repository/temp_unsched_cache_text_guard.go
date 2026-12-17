package repository

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/redis/go-redis/v9"
)

// OpenAI 文本模型限流守卫（service/openai_text_ratelimit_guard.go）的 Redis 载体。
//
// 所有方法都实现 service.OpenAITextRateLimitGuardCache，通过「可选接口 + 类型断言」
// 接入，零 DI 改动。键全部带 openai_text_guard: 前缀，模型名统一哈希成 16 位 token，
// 避免 key 注入与超长；每个 Lua 脚本只操作单个 key。

const (
	openAITextGuardConfigKey     = "openai_text_guard:config"
	openAITextGuardSamplesPrefix = "openai_text_guard:samples:"
	openAITextGuardPeersPrefix   = "openai_text_guard:peers:"
	openAITextGuardStatePrefix   = "openai_text_guard:state:"
	openAITextGuardTrippedPrefix = "openai_text_guard:tripped:"
	openAITextGuardCooledPrefix  = "openai_text_guard:cooled:"
	openAITextGuardAcctPrefix    = "openai_text_guard:acct_models:"
)

var openAITextGuardInstanceID = func() string {
	var buf [4]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return fmt.Sprintf("%08x", uint32(time.Now().UnixNano()))
	}
	return hex.EncodeToString(buf[:])
}()

func openAITextGuardTTL(seconds int) time.Duration {
	if seconds < 1 {
		seconds = 1
	}
	return time.Duration(seconds) * time.Second
}

var openAITextGuardSampleSeq atomic.Uint64

var openAITextGuardRecordSampleScript = redis.NewScript(`
	local key = KEYS[1]
	local event_ms = tonumber(ARGV[1])
	local lookback_ms = tonumber(ARGV[2])
	local member = ARGV[3]
	local max_samples = tonumber(ARGV[4])
	local ttl_seconds = tonumber(ARGV[5])

	redis.call('ZREMRANGEBYSCORE', key, '-inf', event_ms - lookback_ms)
	redis.call('ZADD', key, event_ms, member)
	local count = redis.call('ZCARD', key)
	if count > max_samples then
		redis.call('ZREMRANGEBYRANK', key, 0, count - max_samples - 1)
	end
	redis.call('EXPIRE', key, ttl_seconds)
	return 1
`)

var openAITextGuardReserveCooledScript = redis.NewScript(`
	local key = KEYS[1]
	local now_ms = tonumber(ARGV[1])
	local until_ms = tonumber(ARGV[2])
	local member = ARGV[3]
	local max_slots = tonumber(ARGV[4])

	redis.call('ZREMRANGEBYSCORE', key, '-inf', now_ms)
	local ttl = math.max(60, math.ceil((until_ms - now_ms) / 1000) + 60)
	if redis.call('ZSCORE', key, member) then
		redis.call('ZADD', key, until_ms, member)
		redis.call('EXPIRE', key, ttl)
		return 2
	end
	if redis.call('ZCARD', key) >= max_slots then
		return 0
	end
	redis.call('ZADD', key, until_ms, member)
	redis.call('EXPIRE', key, ttl)
	return 1
`)

func openAITextGuardModelToken(modelKey string) string {
	sum := sha256.Sum256([]byte(strings.ToLower(strings.TrimSpace(modelKey))))
	return hex.EncodeToString(sum[:8])
}

func openAITextGuardAccountMember(accountID int64) string {
	return strconv.FormatInt(accountID, 10)
}

func openAITextGuardSamplesKey(accountID int64, modelToken string) string {
	return fmt.Sprintf("%s%d:%s", openAITextGuardSamplesPrefix, accountID, modelToken)
}

func openAITextGuardStateKey(accountID int64, modelToken string) string {
	return fmt.Sprintf("%s%d:%s", openAITextGuardStatePrefix, accountID, modelToken)
}

func openAITextGuardTrippedKey(accountID int64, modelToken string) string {
	return fmt.Sprintf("%s%d:%s", openAITextGuardTrippedPrefix, accountID, modelToken)
}

func openAITextGuardPeersKey(modelToken string) string {
	return openAITextGuardPeersPrefix + modelToken
}

func openAITextGuardCooledKey(modelToken string) string {
	return openAITextGuardCooledPrefix + modelToken
}

func openAITextGuardAccountModelsKey(accountID int64) string {
	return fmt.Sprintf("%s%d", openAITextGuardAcctPrefix, accountID)
}

func openAITextGuardEncodeSample(sample service.OpenAITextGuardSample) string {
	cold, bad := 0, 0
	if sample.Cold {
		cold = 1
	}
	if sample.Bad {
		bad = 1
	}
	seq := openAITextGuardSampleSeq.Add(1)
	return fmt.Sprintf("%d:%s:%d:%d:%d:%d", sample.EventMs, openAITextGuardInstanceID, seq, sample.TTFTMs, cold, bad)
}

func openAITextGuardDecodeSample(member string) (service.OpenAITextGuardSample, bool) {
	parts := strings.Split(member, ":")
	if len(parts) != 6 {
		return service.OpenAITextGuardSample{}, false
	}
	eventMs, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil {
		return service.OpenAITextGuardSample{}, false
	}
	ttftMs, err := strconv.Atoi(parts[3])
	if err != nil {
		return service.OpenAITextGuardSample{}, false
	}
	return service.OpenAITextGuardSample{
		EventMs: eventMs,
		TTFTMs:  ttftMs,
		Cold:    parts[4] == "1",
		Bad:     parts[5] == "1",
	}, true
}

func (c *tempUnschedCache) GetOpenAITextGuardConfig(ctx context.Context) (string, error) {
	val, err := c.rdb.Get(ctx, openAITextGuardConfigKey).Result()
	if err == redis.Nil {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return val, nil
}

func (c *tempUnschedCache) RecordOpenAITextGuardSample(ctx context.Context, accountID int64, modelKey string, sample service.OpenAITextGuardSample, lookbackSeconds, maxSamples, ttlSeconds int) error {
	if accountID <= 0 || strings.TrimSpace(modelKey) == "" {
		return nil
	}
	if maxSamples < 1 {
		maxSamples = 1
	}
	if lookbackSeconds < 1 {
		lookbackSeconds = 1
	}
	if ttlSeconds < 1 {
		ttlSeconds = 1
	}
	key := openAITextGuardSamplesKey(accountID, openAITextGuardModelToken(modelKey))
	return openAITextGuardRecordSampleScript.Run(
		ctx,
		c.rdb,
		[]string{key},
		sample.EventMs,
		lookbackSeconds*1000,
		openAITextGuardEncodeSample(sample),
		maxSamples,
		ttlSeconds,
	).Err()
}

func (c *tempUnschedCache) ListOpenAITextGuardSamples(ctx context.Context, accountID int64, modelKey string, sinceMs int64, limit int) ([]service.OpenAITextGuardSample, error) {
	if accountID <= 0 || strings.TrimSpace(modelKey) == "" {
		return nil, nil
	}
	key := openAITextGuardSamplesKey(accountID, openAITextGuardModelToken(modelKey))
	members, err := c.rdb.ZRangeByScore(ctx, key, &redis.ZRangeBy{
		Min: strconv.FormatInt(sinceMs, 10),
		Max: "+inf",
	}).Result()
	if err != nil {
		return nil, err
	}
	samples := make([]service.OpenAITextGuardSample, 0, len(members))
	for _, member := range members {
		sample, ok := openAITextGuardDecodeSample(member)
		if !ok {
			continue
		}
		samples = append(samples, sample)
	}
	if limit > 0 && len(samples) > limit {
		samples = samples[len(samples)-limit:]
	}
	return samples, nil
}

func (c *tempUnschedCache) RegisterOpenAITextGuardPeer(ctx context.Context, modelKey string, accountID int64, ttlSeconds int) error {
	if accountID <= 0 || strings.TrimSpace(modelKey) == "" {
		return nil
	}
	if ttlSeconds < 1 {
		ttlSeconds = 1
	}
	key := openAITextGuardPeersKey(openAITextGuardModelToken(modelKey))
	pipe := c.rdb.Pipeline()
	pipe.SAdd(ctx, key, openAITextGuardAccountMember(accountID))
	pipe.Expire(ctx, key, openAITextGuardTTL(ttlSeconds))
	_, err := pipe.Exec(ctx)
	return err
}

func (c *tempUnschedCache) ListOpenAITextGuardPeers(ctx context.Context, modelKey string, limit int) ([]int64, error) {
	if strings.TrimSpace(modelKey) == "" {
		return nil, nil
	}
	members, err := c.rdb.SMembers(ctx, openAITextGuardPeersKey(openAITextGuardModelToken(modelKey))).Result()
	if err != nil {
		return nil, err
	}
	peers := make([]int64, 0, len(members))
	for _, member := range members {
		id, convErr := strconv.ParseInt(member, 10, 64)
		if convErr != nil || id <= 0 {
			continue
		}
		peers = append(peers, id)
		if limit > 0 && len(peers) >= limit {
			break
		}
	}
	return peers, nil
}

func (c *tempUnschedCache) GetOpenAITextGuardState(ctx context.Context, accountID int64, modelKey string) (service.OpenAITextGuardState, bool, error) {
	if accountID <= 0 || strings.TrimSpace(modelKey) == "" {
		return service.OpenAITextGuardState{}, false, nil
	}
	val, err := c.rdb.Get(ctx, openAITextGuardStateKey(accountID, openAITextGuardModelToken(modelKey))).Result()
	if err == redis.Nil {
		return service.OpenAITextGuardState{}, false, nil
	}
	if err != nil {
		return service.OpenAITextGuardState{}, false, err
	}
	return service.DecodeOpenAITextGuardState(val)
}

func (c *tempUnschedCache) SetOpenAITextGuardState(ctx context.Context, accountID int64, modelKey string, state service.OpenAITextGuardState, ttlSeconds int) error {
	if accountID <= 0 || strings.TrimSpace(modelKey) == "" {
		return nil
	}
	if ttlSeconds < 1 {
		ttlSeconds = 1
	}
	raw, err := service.EncodeOpenAITextGuardState(state)
	if err != nil {
		return err
	}
	return c.rdb.Set(ctx, openAITextGuardStateKey(accountID, openAITextGuardModelToken(modelKey)), raw, openAITextGuardTTL(ttlSeconds)).Err()
}

func (c *tempUnschedCache) TrySetOpenAITextGuardTripped(ctx context.Context, accountID int64, modelKey string, untilMs int64, ttlSeconds int) (bool, error) {
	if accountID <= 0 || strings.TrimSpace(modelKey) == "" {
		return false, nil
	}
	if ttlSeconds < 1 {
		ttlSeconds = 1
	}
	return c.rdb.SetNX(ctx, openAITextGuardTrippedKey(accountID, openAITextGuardModelToken(modelKey)), strconv.FormatInt(untilMs, 10), openAITextGuardTTL(ttlSeconds)).Result()
}

func (c *tempUnschedCache) DeleteOpenAITextGuardTripped(ctx context.Context, accountID int64, modelKey string) error {
	if accountID <= 0 || strings.TrimSpace(modelKey) == "" {
		return nil
	}
	return c.rdb.Del(ctx, openAITextGuardTrippedKey(accountID, openAITextGuardModelToken(modelKey))).Err()
}

// ReserveOpenAITextGuardCooledSlot 返回 0=已达同模型并发冷却上限、1=本次新增占位、
// 2=该账号已在冷却集合中（只延长自己的到期时间，不改其他成员）。
func (c *tempUnschedCache) ReserveOpenAITextGuardCooledSlot(ctx context.Context, modelKey string, accountID int64, untilMs, nowMs int64, maxSlots int) (int, error) {
	if accountID <= 0 || strings.TrimSpace(modelKey) == "" {
		return 0, nil
	}
	if maxSlots < 1 {
		maxSlots = 1
	}
	result, err := openAITextGuardReserveCooledScript.Run(
		ctx,
		c.rdb,
		[]string{openAITextGuardCooledKey(openAITextGuardModelToken(modelKey))},
		nowMs,
		untilMs,
		openAITextGuardAccountMember(accountID),
		maxSlots,
	).Int()
	if err != nil {
		return 0, err
	}
	return result, nil
}

func (c *tempUnschedCache) ReleaseOpenAITextGuardCooledSlot(ctx context.Context, modelKey string, accountID int64) error {
	if accountID <= 0 || strings.TrimSpace(modelKey) == "" {
		return nil
	}
	return c.rdb.ZRem(ctx, openAITextGuardCooledKey(openAITextGuardModelToken(modelKey)), openAITextGuardAccountMember(accountID)).Err()
}

func (c *tempUnschedCache) RegisterOpenAITextGuardAccountModel(ctx context.Context, accountID int64, modelKey string, ttlSeconds int) error {
	if accountID <= 0 || strings.TrimSpace(modelKey) == "" {
		return nil
	}
	if ttlSeconds < 1 {
		ttlSeconds = 1
	}
	key := openAITextGuardAccountModelsKey(accountID)
	pipe := c.rdb.Pipeline()
	pipe.SAdd(ctx, key, openAITextGuardModelToken(modelKey))
	pipe.Expire(ctx, key, openAITextGuardTTL(ttlSeconds))
	_, err := pipe.Exec(ctx)
	return err
}

func (c *tempUnschedCache) ListOpenAITextGuardAccountModels(ctx context.Context, accountID int64) ([]string, error) {
	if accountID <= 0 {
		return nil, nil
	}
	return c.rdb.SMembers(ctx, openAITextGuardAccountModelsKey(accountID)).Result()
}

// ClearOpenAITextGuardAccount 清理某账号在守卫里的全部 Redis 状态。modelTokens 来自
// ListOpenAITextGuardAccountModels（已哈希的 token），范围有界，不需要 SCAN。
func (c *tempUnschedCache) ClearOpenAITextGuardAccount(ctx context.Context, accountID int64, modelTokens []string) error {
	if accountID <= 0 {
		return nil
	}
	pipe := c.rdb.Pipeline()
	member := openAITextGuardAccountMember(accountID)
	for _, token := range modelTokens {
		token = strings.TrimSpace(token)
		if token == "" {
			continue
		}
		pipe.Del(ctx, openAITextGuardSamplesKey(accountID, token), openAITextGuardStateKey(accountID, token), openAITextGuardTrippedKey(accountID, token))
		pipe.SRem(ctx, openAITextGuardPeersKey(token), member)
		pipe.ZRem(ctx, openAITextGuardCooledKey(token), member)
	}
	pipe.Del(ctx, openAITextGuardAccountModelsKey(accountID))
	_, err := pipe.Exec(ctx)
	return err
}
