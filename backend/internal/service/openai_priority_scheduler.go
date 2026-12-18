package service

import (
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// OpenAI 严格优先级调度（v1，2026-12-18）。
//
// 目标：对 platform=openai 的普通（非 composite pool）请求，只在当前可调度的
// 账号中取 priority 数值最小的一档作为候选；只有这一档没有可调度账号时才看
// 下一档。这样“性价比最高”的高优先级账号会优先承接流量，只有限流/停调/不支持
// 模型等不可调度状态才会按优先级往下切。
//
// 只作用于高级调度器（openai_account_scheduler.go）；当前线上
// openai_advanced_scheduler_enabled=true。legacy 调度路径不在 v1 范围。
//
// 关键语义：
//   - 同一 priority 数值是同一档，档内共享流量（沿用现有负载/粘性/权重逻辑）。
//   - 档内并发满（账号健康但暂时没有空槽）时，按原调度器的 WaitPlan 等待，
//     不会因为“忙”自动跳到下一档；只有不可调度（含模型级限流）才降档。
//   - 普通 session sticky 在严格模式下只会在最高档内生效；低档粘性账号不会被
//     直接选中（生产建议保持 openai_advanced_scheduler_sticky_weighted_enabled=true）。
//   - previous_response_id 的归属/迁移层在严格过滤之前运行：协议要求保留原账号
//     的续链仍保持原账号，只有允许迁移的 previous_response_id 才参与严格分档。
//   - composite account_pool、Grok 等其他平台不启用本策略。
//
// 配置存放在 Redis，复用既有 tempUnschedCache 的 Redis 客户端（可选接口 + 类型
// 断言，零 DI 改动）；默认缺失/坏配置均关闭，进程内缓存 30 秒。

const (
	openAIPrioritySchedulerConfigKey          = "openai_priority_scheduler:config"
	openAIPrioritySchedulerConfigCacheTTL     = 30 * time.Second
	openAIPrioritySchedulerConfigFetchTimeout = 200 * time.Millisecond
)

type openAIPrioritySchedulerConfig struct {
	Enabled bool `json:"enabled"`
}

type openAIPrioritySchedulerConfigCache interface {
	GetOpenAIPrioritySchedulerConfig(ctx context.Context) (string, error)
}

type openAIPrioritySchedulerConfigEntry struct {
	cfg   openAIPrioritySchedulerConfig
	at    time.Time
	valid bool
}

var (
	openAIPrioritySchedulerConfigState   atomic.Pointer[openAIPrioritySchedulerConfigEntry]
	openAIPrioritySchedulerConfigFetchMu sync.Mutex
)

func resetOpenAIPrioritySchedulerConfigCacheForTest() {
	openAIPrioritySchedulerConfigState.Store(nil)
}

func parseOpenAIPrioritySchedulerConfig(raw string) (openAIPrioritySchedulerConfig, error) {
	cfg := openAIPrioritySchedulerConfig{}
	if strings.TrimSpace(raw) == "" {
		return cfg, nil
	}
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		return openAIPrioritySchedulerConfig{}, err
	}
	return cfg, nil
}

// openAIPrioritySchedulerConfig 读取配置（30s 缓存）。
// Redis 不可用时：曾经成功读取过则沿用上一次有效配置；从未成功则默认关闭。
// 配置 JSON 非法时：按关闭处理并记录日志（避免写错配置静默改变调度）。
func (s *OpenAIGatewayService) openAIPrioritySchedulerConfig(ctx context.Context) openAIPrioritySchedulerConfig {
	if ctx == nil {
		ctx = context.Background()
	}
	now := time.Now()
	entry := openAIPrioritySchedulerConfigState.Load()
	if entry != nil && entry.valid && now.Sub(entry.at) < openAIPrioritySchedulerConfigCacheTTL {
		return entry.cfg
	}
	// 只允许一个请求刷新配置；其他并发请求先使用旧值（没有旧值则关闭）。
	if !openAIPrioritySchedulerConfigFetchMu.TryLock() {
		if entry != nil && entry.valid {
			return entry.cfg
		}
		return openAIPrioritySchedulerConfig{}
	}
	defer openAIPrioritySchedulerConfigFetchMu.Unlock()

	entry = openAIPrioritySchedulerConfigState.Load()
	if entry != nil && entry.valid && now.Sub(entry.at) < openAIPrioritySchedulerConfigCacheTTL {
		return entry.cfg
	}

	cfg := openAIPrioritySchedulerConfig{}
	var cache openAIPrioritySchedulerConfigCache
	if s != nil && s.rateLimitService != nil {
		cache, _ = s.rateLimitService.tempUnschedCache.(openAIPrioritySchedulerConfigCache)
	}
	if cache != nil {
		fetchCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), openAIPrioritySchedulerConfigFetchTimeout)
		raw, err := cache.GetOpenAIPrioritySchedulerConfig(fetchCtx)
		cancel()
		if err != nil {
			slog.Warn("openai_priority_scheduler_config_read_failed", "error", err)
			if entry != nil && entry.valid {
				cfg = entry.cfg
			}
		} else if parsed, parseErr := parseOpenAIPrioritySchedulerConfig(raw); parseErr != nil {
			slog.Warn("openai_priority_scheduler_config_invalid", "error", parseErr)
		} else {
			cfg = parsed
		}
	}
	openAIPrioritySchedulerConfigState.Store(&openAIPrioritySchedulerConfigEntry{cfg: cfg, at: now, valid: true})
	return cfg
}

// openAIStrictPrioritySchedulingActive 判断本次请求是否启用严格优先级。
func (s *OpenAIGatewayService) openAIStrictPrioritySchedulingActive(ctx context.Context, req OpenAIAccountScheduleRequest) bool {
	if s == nil || req.Platform != PlatformOpenAI {
		return false
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if openAICompositePoolActive(ctx) {
		return false
	}
	return s.openAIPrioritySchedulerConfig(ctx).Enabled
}

// filterOpenAIStrictPriorityTier 把候选账号限制在“当前可调度的最高优先级档”。
// 调用方已完成平台/能力/分组/利润/渠道/运行时熔断等过滤；这里额外确认模型级
// 可调度性（含 model_rate_limits），避免高级调度器初筛未检查模型级限流时把已经
// 被守卫/其他机制暂停的最高档账号误当成可用，从而挡住下一档。
func (s *OpenAIGatewayService) filterOpenAIStrictPriorityTier(ctx context.Context, req OpenAIAccountScheduleRequest, accounts []*Account) []*Account {
	if len(accounts) == 0 {
		return nil
	}
	// 保留粘性（2026-12-18 用户决定）：当请求仍有一个可调度的粘性账号（即使
	// 它的 priority 数值更差）时，该会话继续留在原账号，避免把用户的热缓存迁走。
	// 只在 stickyWeighted 路径处理；非 weighted 路径的 selectBySessionHash 层已先行
	// 处理并直接返回。粘性账号若已不可调度（限流/停调等）则不保留，按正常档位选号。
	if req.StickyWeighted {
		for _, stickyID := range []int64{req.StickyPreviousAccountID, req.StickyAccountID} {
			if stickyID <= 0 {
				continue
			}
			for _, account := range accounts {
				if account == nil || account.ID != stickyID || !account.IsOpenAI() {
					continue
				}
				if account.IsSchedulableForModelWithContext(ctx, req.RequestedModel) {
					return []*Account{account}
				}
			}
		}
	}
	eligible := make([]*Account, 0, len(accounts))
	bestPriority := 0
	found := false
	for _, account := range accounts {
		if account == nil || !account.IsOpenAI() {
			continue
		}
		if !account.IsSchedulableForModelWithContext(ctx, req.RequestedModel) {
			continue
		}
		eligible = append(eligible, account)
		priority := openAIAccountSchedulingPriority(account)
		if !found || priority < bestPriority {
			bestPriority = priority
			found = true
		}
	}
	if !found {
		return nil
	}
	filtered := make([]*Account, 0, len(eligible))
	for _, account := range eligible {
		if openAIAccountSchedulingPriority(account) == bestPriority {
			filtered = append(filtered, account)
		}
	}
	return filtered
}
