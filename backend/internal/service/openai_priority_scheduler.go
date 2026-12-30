package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// OpenAI 严格优先级调度（v1：2026-12-18；v2 粘性上限 + 主动探测：2026-12-19）。
//
// 目标：对 platform=openai 的普通（非 composite pool）请求，只在当前可调度的
// 账号中取 priority 数值最小的一档作为候选；只有这一档没有可调度账号时才看
// 下一档。
//
// v2 语义（按用户 2026-12-19 决定）：
//   - 普通 session 粘性最多保留 30 分钟（带抖动，默认 25–30 分钟）；到期且当前
//     粘性账号处于更低优先级档时，只有最高档账号通过主动探测才允许迁移。
//   - previous_response_id 强绑定继续保留；带不可迁移 previous_response_id 的
//     请求不做粘性过期迁移（协议安全优先）。
//   - 主动探测：对最高档候选账号 × 当前模型发极小真实 Responses 请求，要求连续
//     成功且首字达标后健康状态才有效；探测失败/过期时保留旧粘性。
//   - 保留只读统计（Redis 日计数），用于确认 previous_response / session sticky /
//     load balance 各占比；默认开启，不影响调度结果。
//
// 只作用于高级调度器（openai_account_scheduler.go）；当前线上
// openai_advanced_scheduler_enabled=true。legacy 调度路径不在范围。
//
// 配置存放在 Redis，复用既有 tempUnschedCache 的 Redis 客户端（可选接口 + 类型
// 断言，零 DI 改动）；默认缺失/坏配置均关闭。

const (
	openAIPrioritySchedulerConfigKey          = "openai_priority_scheduler:config"
	openAIPrioritySchedulerConfigCacheTTL     = 30 * time.Second
	openAIPrioritySchedulerConfigFetchTimeout = 200 * time.Millisecond
	openAIPrioritySchedulerRedisTimeout       = 200 * time.Millisecond
	openAIPrioritySchedulerStatsWriteTimeout  = 50 * time.Millisecond
	openAIPrioritySchedulerStatsKeyPrefix     = "openai_priority_scheduler:stats:"
	openAIPrioritySchedulerStatsTTLSeconds    = 8 * 24 * 3600

	defaultOpenAIPriorityStickyMaxAgeSeconds = 1800 // 30 分钟
	defaultOpenAIPriorityStickyJitterSeconds = 300  // 有效上限 25–30 分钟
	defaultOpenAIPriorityProbeTTFTMs         = 10000
	defaultOpenAIPriorityProbeSuccessCount   = 3
	defaultOpenAIPriorityProbeIntervalSec    = 30
	defaultOpenAIPriorityProbeValidSeconds   = 900

	minOpenAIPriorityStickyMaxAgeSeconds = 60
	maxOpenAIPriorityStickyMaxAgeSeconds = 86400
	minOpenAIPriorityProbeTTFTMs         = 1000
	maxOpenAIPriorityProbeTTFTMs         = 60000
	minOpenAIPriorityProbeSuccessCount   = 1
	maxOpenAIPriorityProbeSuccessCount   = 10
	minOpenAIPriorityProbeIntervalSec    = 5
	maxOpenAIPriorityProbeIntervalSec    = 600
	minOpenAIPriorityProbeValidSeconds   = 60
	maxOpenAIPriorityProbeValidSeconds   = 3600
)

type openAIPriorityProbeConfig struct {
	Enabled         bool `json:"enabled"`
	TTFTMs          int  `json:"ttft_ms"`
	SuccessCount    int  `json:"success_count"`
	IntervalSeconds int  `json:"interval_seconds"`
	ValidSeconds    int  `json:"valid_seconds"`
}

type openAIPrioritySchedulerConfig struct {
	Enabled             bool                      `json:"enabled"`
	StickyMaxAgeSeconds int                       `json:"sticky_max_age_seconds"`
	StickyJitterSeconds int                       `json:"sticky_jitter_seconds"`
	StatsEnabled        bool                      `json:"stats_enabled"`
	Probe               openAIPriorityProbeConfig `json:"probe"`
}

func defaultOpenAIPrioritySchedulerConfig() openAIPrioritySchedulerConfig {
	return openAIPrioritySchedulerConfig{
		StickyMaxAgeSeconds: defaultOpenAIPriorityStickyMaxAgeSeconds,
		StickyJitterSeconds: defaultOpenAIPriorityStickyJitterSeconds,
		StatsEnabled:        true,
		Probe: openAIPriorityProbeConfig{
			Enabled:         true,
			TTFTMs:          defaultOpenAIPriorityProbeTTFTMs,
			SuccessCount:    defaultOpenAIPriorityProbeSuccessCount,
			IntervalSeconds: defaultOpenAIPriorityProbeIntervalSec,
			ValidSeconds:    defaultOpenAIPriorityProbeValidSeconds,
		},
	}
}

func openAIPriorityClampInt(value, minValue, maxValue int) int {
	if value < minValue {
		return minValue
	}
	if value > maxValue {
		return maxValue
	}
	return value
}

func normalizeOpenAIPrioritySchedulerConfig(cfg openAIPrioritySchedulerConfig) openAIPrioritySchedulerConfig {
	if cfg.StickyMaxAgeSeconds < 0 {
		cfg.StickyMaxAgeSeconds = 0
	}
	if cfg.StickyMaxAgeSeconds > 0 {
		cfg.StickyMaxAgeSeconds = openAIPriorityClampInt(cfg.StickyMaxAgeSeconds, minOpenAIPriorityStickyMaxAgeSeconds, maxOpenAIPriorityStickyMaxAgeSeconds)
	}
	if cfg.StickyMaxAgeSeconds == 0 {
		cfg.StickyJitterSeconds = 0
	} else {
		maxJitter := cfg.StickyMaxAgeSeconds / 2
		if maxJitter < 0 {
			maxJitter = 0
		}
		cfg.StickyJitterSeconds = openAIPriorityClampInt(cfg.StickyJitterSeconds, 0, maxJitter)
	}
	cfg.Probe.TTFTMs = openAIPriorityClampInt(cfg.Probe.TTFTMs, minOpenAIPriorityProbeTTFTMs, maxOpenAIPriorityProbeTTFTMs)
	cfg.Probe.SuccessCount = openAIPriorityClampInt(cfg.Probe.SuccessCount, minOpenAIPriorityProbeSuccessCount, maxOpenAIPriorityProbeSuccessCount)
	cfg.Probe.IntervalSeconds = openAIPriorityClampInt(cfg.Probe.IntervalSeconds, minOpenAIPriorityProbeIntervalSec, maxOpenAIPriorityProbeIntervalSec)
	cfg.Probe.ValidSeconds = openAIPriorityClampInt(cfg.Probe.ValidSeconds, minOpenAIPriorityProbeValidSeconds, maxOpenAIPriorityProbeValidSeconds)
	return cfg
}

type openAIPrioritySchedulerConfigCache interface {
	GetOpenAIPrioritySchedulerConfig(ctx context.Context) (string, error)
}

type openAIPrioritySchedulerStateCache interface {
	GetOpenAIPrioritySchedulerKV(ctx context.Context, key string) (string, error)
	SetOpenAIPrioritySchedulerKV(ctx context.Context, key, value string, ttlSeconds int) error
	TryLockOpenAIPrioritySchedulerKey(ctx context.Context, key string, ttlSeconds int) (bool, error)
}

type openAIPrioritySchedulerStickyAgeCache interface {
	EnsureOpenAIPrioritySchedulerStickyAge(ctx context.Context, key string, accountID int64, nowMs int64, ttlSeconds int) (int64, error)
}

type openAIPrioritySchedulerStatsCache interface {
	IncrOpenAIPrioritySchedulerStats(ctx context.Context, key string, fields map[string]int64, ttlSeconds int) error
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
	cfg := defaultOpenAIPrioritySchedulerConfig()
	if strings.TrimSpace(raw) == "" {
		return normalizeOpenAIPrioritySchedulerConfig(cfg), nil
	}
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		return openAIPrioritySchedulerConfig{}, err
	}
	return normalizeOpenAIPrioritySchedulerConfig(cfg), nil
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

func (s *OpenAIGatewayService) openAIPriorityStateCache() openAIPrioritySchedulerStateCache {
	if s == nil || s.rateLimitService == nil {
		return nil
	}
	cache, _ := s.rateLimitService.tempUnschedCache.(openAIPrioritySchedulerStateCache)
	if cache == nil {
		return nil
	}
	return cache
}

func (s *OpenAIGatewayService) openAIPriorityStickyAgeCache() openAIPrioritySchedulerStickyAgeCache {
	if s == nil || s.rateLimitService == nil {
		return nil
	}
	cache, _ := s.rateLimitService.tempUnschedCache.(openAIPrioritySchedulerStickyAgeCache)
	if cache == nil {
		return nil
	}
	return cache
}

func (s *OpenAIGatewayService) openAIPriorityStatsCache() openAIPrioritySchedulerStatsCache {
	if s == nil || s.rateLimitService == nil {
		return nil
	}
	cache, _ := s.rateLimitService.tempUnschedCache.(openAIPrioritySchedulerStatsCache)
	if cache == nil {
		return nil
	}
	return cache
}

func openAIPriorityModelToken(model string) string {
	sum := sha256.Sum256([]byte(strings.ToLower(strings.TrimSpace(model))))
	return hex.EncodeToString(sum[:8])
}

// openAIStrictPrioritySchedulingActive 判断本次请求是否启用严格优先级。
func (s *OpenAIGatewayService) openAIStrictPrioritySchedulingActive(ctx context.Context, req OpenAIAccountScheduleRequest) bool {
	if s == nil || (req.Platform != PlatformOpenAI && req.Platform != PlatformDeepseek) {
		return false
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if openAICompositePoolActive(ctx) {
		return false
	}
	if req.Platform == PlatformDeepseek {
		cfg, ok := s.smartForGroup(ctx, req.GroupID)
		return ok && cfg.StrictDS && !cfg.DryRun
	}
	return s.openAIPrioritySchedulerConfig(ctx).Enabled
}

// filterOpenAIStrictPriorityTier 把候选账号限制在“当前可调度的最高优先级档”。
// 调用方已完成平台/能力/分组/利润/渠道/运行时熔断等过滤；这里额外确认模型级
// 可调度性（含 model_rate_limits）。
//
// 返回的 second 值 migrated=true 表示：本次请求因 30 分钟粘性上限 + 主动探测
// 通过而从低档粘性账号迁移到最高档，调用方应清除旧粘性偏好，避免加权/回退再次
// 选回旧账号。
func (s *OpenAIGatewayService) filterOpenAIStrictPriorityTier(ctx context.Context, req OpenAIAccountScheduleRequest, accounts []*Account) ([]*Account, bool) {
	if len(accounts) == 0 {
		return nil, false
	}
	cfg := s.openAIPrioritySchedulerConfig(ctx)
	eligible := make([]*Account, 0, len(accounts))
	var stickyPrev, stickySession *Account
	for _, account := range accounts {
		if account == nil || !account.IsOpenAI() {
			continue
		}
		if !account.IsSchedulableForModelWithContext(ctx, req.RequestedModel) {
			continue
		}
		eligible = append(eligible, account)
		if req.StickyPreviousAccountID > 0 && account.ID == req.StickyPreviousAccountID {
			stickyPrev = account
		}
		if req.StickyAccountID > 0 && account.ID == req.StickyAccountID {
			stickySession = account
		}
	}
	if len(eligible) == 0 {
		return nil, false
	}
	bestPriority := openAIAccountSchedulingPriority(eligible[0])
	for _, account := range eligible[1:] {
		if priority := openAIAccountSchedulingPriority(account); priority < bestPriority {
			bestPriority = priority
		}
	}
	top := make([]*Account, 0, len(eligible))
	for _, account := range eligible {
		if openAIAccountSchedulingPriority(account) == bestPriority {
			top = append(top, account)
		}
	}

	// 保留粘性（2026-12-18 决定）+ 粘性上限 30 分钟（2026-12-19 决定）：
	// - previous_response 偏好（stickyPrev）始终保留，不做搬迁；
	// - session 粘性账号仍在最高档时继续保留；
	// - session 粘性账号在更低档且未超过上限时保留；
	// - 超过上限后，只有最高档至少一个账号通过主动探测才迁移；
	//   探测未通过/过期时继续保留旧粘性，避免把用户切到慢账号。
	if req.StickyWeighted {
		if stickyPrev != nil {
			return []*Account{stickyPrev}, false
		}
		if stickySession != nil {
			if openAIAccountSchedulingPriority(stickySession) <= bestPriority {
				return []*Account{stickySession}, false
			}
			if s.openAIPriorityStickyCanAge(req) && s.openAIPriorityStickyAgeExpired(ctx, cfg, req, stickySession, time.Now().UnixMilli()) {
				healthy, anyHealthy := s.openAIPriorityHealthyTopAccounts(ctx, cfg, req, top, time.Now().UnixMilli())
				if anyHealthy {
					return healthy, true
				}
			}
			return []*Account{stickySession}, false
		}
	}

	return top, false
}

// recordOpenAIPrioritySchedulerStats 记录只读分层统计（不改变调度结果）。
// 失败/超时静默忽略；统计键按 group + model + 服务器本地自然日聚合。
func (s *OpenAIGatewayService) recordOpenAIPrioritySchedulerStats(ctx context.Context, req OpenAIAccountScheduleRequest, decision OpenAIAccountScheduleDecision) {
	if s == nil || req.Platform != PlatformOpenAI || decision.SelectedAccountID <= 0 {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if !s.openAIStrictPrioritySchedulingActive(ctx, req) {
		return
	}
	cfg := s.openAIPrioritySchedulerConfig(ctx)
	if !cfg.StatsEnabled {
		return
	}
	cache := s.openAIPriorityStatsCache()
	if cache == nil {
		return
	}
	fields := map[string]int64{"total": 1}
	hasPrev := strings.TrimSpace(req.PreviousResponseID) != ""
	hasSession := strings.TrimSpace(req.SessionHash) != ""
	if hasPrev {
		fields["req_previous_response"] = 1
	}
	if hasSession {
		fields["req_session_hash"] = 1
	}
	if hasPrev && hasSession {
		fields["req_previous_response_and_session"] = 1
	}
	switch decision.Layer {
	case openAIAccountScheduleLayerPreviousResponse:
		fields["layer_previous_response"] = 1
	case openAIAccountScheduleLayerSessionSticky:
		fields["layer_session_sticky"] = 1
	case openAIAccountScheduleLayerLoadBalance:
		fields["layer_load_balance"] = 1
	case openAIAccountScheduleLayerGuardianParent:
		fields["layer_guardian_parent"] = 1
	}
	if decision.StickyPreviousHit {
		fields["hit_previous_response"] = 1
	}
	if decision.StickySessionHit {
		fields["hit_session_sticky"] = 1
	}
	if decision.StickyPreviousHit || decision.StickySessionHit {
		fields["hit_sticky_any"] = 1
	}
	if decision.SelectedAccountID > 0 {
		fields[fmt.Sprintf("account_%d", decision.SelectedAccountID)] = 1
	}
	groupID := int64(0)
	if req.GroupID != nil {
		groupID = *req.GroupID
	}
	key := fmt.Sprintf("%s%d:%s:%s", openAIPrioritySchedulerStatsKeyPrefix, groupID, openAIPriorityModelToken(req.RequestedModel), time.Now().Format("20060102"))
	statsCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), openAIPrioritySchedulerStatsWriteTimeout)
	defer cancel()
	_ = cache.IncrOpenAIPrioritySchedulerStats(statsCtx, key, fields, openAIPrioritySchedulerStatsTTLSeconds)
}
