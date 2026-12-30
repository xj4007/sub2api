package service

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"math"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// OpenAI 文本模型限流守卫（v3：30s 首字计数触发 + 账号级暂停 + 最低可用账号保护）。
//
// 目标：只针对 platform=openai 账户的文本模型，在「上游 429」或「首字延迟持续异常」时
// 临时停掉该 (账号, 模型) 的调度，请求自动转到同组其他正常账号；冷却到期自动恢复，
// 无需人工启动账号。
//
// 设计要点：
//   - 停用动作复用既有模型级冷却 accounts.extra.model_rate_limits[<上游模型>]，
//     不改 PostgreSQL schema、不改账号 status/schedulable。
//   - 配置与运行状态全部放 Redis，带内置默认值；Redis 故障 / 配置缺失 / 坏 JSON 一律
//     fail-open（不做任何状态变更）。默认 enabled=false、dry_run=true。
//   - 判定只看首字延迟（first_token_ms）与失败/超时；输出 token 速度不作为判据。
//   - v3 触发（2026-12-18 二次调整）：最近 lookback（默认 10 分钟）窗口内，首字 ≥30s
//     （或失败/超时）的样本累计 ≥8 次 → 暂停。20s 规则已废除。
//     冷启动样本（无缓存且大上下文）只在首字 ≥30s 时计入，避免恢复后第一跳误判。
//   - 冷却默认 5 分钟，退避后最高 10 分钟（5 → 10，封顶 10）；
//     冷却到期后真实流量按同一规则重新评估（新样本不会看到冷却前旧样本）。
//   - 最低可用账号保护：冷却前若该模型当前可调度账号数 - 1 < min_available_accounts_per_model
//     （默认 2）则跳过，不再冷却，等待已冷却账号恢复。4xx/5xx 上游响应不再计入 bad 样本。
//   - 恢复后不迁回已绑定其他账号的热会话（既有粘性会话语义），因此不会二次破坏
//     用户在上游的缓存；新会话按账号 priority 自然优先回低价账号。
//
// 本文件只包含守卫逻辑；Redis 载体在 repository/temp_unsched_cache_text_guard.go，
// 原子 only-extend 写在 repository/account_repo_model_rate_limit_if_later.go。

const (
	// openAITextRateLimitGuardReason 写入 model_rate_limits[scope].reason 的固定值。
	openAITextRateLimitGuardReason = "openai_text_rate_limit_guard"

	openAITextGuardQueueSize     = 256
	openAITextGuardConfigTTL     = 30 * time.Second
	openAITextGuardConfigTimeout = 200 * time.Millisecond
	openAITextGuardRedisTimeout  = 2 * time.Second
	openAITextGuardDBTimeout     = 3 * time.Second

	openAITextGuardSampleTTLSeconds       = 900
	openAITextGuardStateTTLSeconds        = 86400
	openAITextGuardAccountModelsTTLSecond = 86400

	openAITextGuardModeDryRun = "dry_run"
	openAITextGuardModeLive   = "live"
)

// OpenAITextGuardSample 是一条已完成请求的观测样本。
type OpenAITextGuardSample struct {
	EventMs int64 `json:"event_ms"`
	TTFTMs  int   `json:"ttft_ms"`
	// Cold 表示该请求没有命中上游缓存且输入较大（恢复后的第一跳），阈值单独放宽。
	Cold bool `json:"cold"`
	// Bad 表示被计入的失败/超时/流中断（4xx/5xx 上游响应在调用方已过滤），没有可用的首字延迟。
	Bad bool `json:"bad"`
}

// OpenAITextGuardState 是每个 (账号, 模型) 的守卫运行状态（存 Redis JSON）。
type OpenAITextGuardState struct {
	GuardMode       string `json:"guard_mode"`
	Trips           int    `json:"trips"`
	LastTripMs      int64  `json:"last_trip_ms"`
	CooldownUntilMs int64  `json:"cooldown_until_ms"`
	IgnoreBeforeMs  int64  `json:"ignore_before_ms"`
}

// EncodeOpenAITextGuardState / DecodeOpenAITextGuardState 供 Redis 载体序列化状态。
func EncodeOpenAITextGuardState(state OpenAITextGuardState) (string, error) {
	raw, err := json.Marshal(state)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

func DecodeOpenAITextGuardState(raw string) (OpenAITextGuardState, bool, error) {
	state := OpenAITextGuardState{}
	if strings.TrimSpace(raw) == "" {
		return state, false, nil
	}
	if err := json.Unmarshal([]byte(raw), &state); err != nil {
		return OpenAITextGuardState{}, false, err
	}
	return state, true, nil
}

// OpenAITextRateLimitGuardCache 是守卫需要的 Redis 能力（可选接口）。
// 由 repository 层的 *tempUnschedCache 实现，通过类型断言接入，零 DI 改动。
type OpenAITextRateLimitGuardCache interface {
	GetOpenAITextGuardConfig(ctx context.Context) (string, error)
	RecordOpenAITextGuardSample(ctx context.Context, accountID int64, modelKey string, sample OpenAITextGuardSample, lookbackSeconds, maxSamples, ttlSeconds int) error
	ListOpenAITextGuardSamples(ctx context.Context, accountID int64, modelKey string, sinceMs int64, limit int) ([]OpenAITextGuardSample, error)
	GetOpenAITextGuardState(ctx context.Context, accountID int64, modelKey string) (OpenAITextGuardState, bool, error)
	SetOpenAITextGuardState(ctx context.Context, accountID int64, modelKey string, state OpenAITextGuardState, ttlSeconds int) error
	TrySetOpenAITextGuardTripped(ctx context.Context, accountID int64, modelKey string, untilMs int64, ttlSeconds int) (bool, error)
	DeleteOpenAITextGuardTripped(ctx context.Context, accountID int64, modelKey string) error
	// ReserveOpenAITextGuardCooledSlot 返回 0=已达上限、1=本次新增占位、2=已存在。
	ReserveOpenAITextGuardCooledSlot(ctx context.Context, modelKey string, accountID int64, untilMs, nowMs int64, maxSlots int) (int, error)
	ReleaseOpenAITextGuardCooledSlot(ctx context.Context, modelKey string, accountID int64) error
	RegisterOpenAITextGuardAccountModel(ctx context.Context, accountID int64, modelKey string, ttlSeconds int) error
	// ListOpenAITextGuardAccountModels 返回已哈希的模型 token，供 Clear 使用。
	ListOpenAITextGuardAccountModels(ctx context.Context, accountID int64) ([]string, error)
	ClearOpenAITextGuardAccount(ctx context.Context, accountID int64, modelTokens []string) error
}

// openAIModelRateLimitIfLaterWriter 是可选的原子 only-extend 写接口，
// 由 repository 层的 *accountRepository 实现。
type openAIModelRateLimitIfLaterWriter interface {
	SetModelRateLimitIfLater(ctx context.Context, id int64, scope string, resetAt time.Time, reason string) (bool, error)
}

// openAITextGuardSchedulableCounter 是可选的「该模型当前可调度账号数」查询接口，
// 由 repository 层的 *accountRepository 实现；用于最低可用账号保护。
type openAITextGuardSchedulableCounter interface {
	CountOpenAITextGuardSchedulableAccounts(ctx context.Context, modelKey string) (int, error)
}

// OpenAITextGuardSessionStreakCache 是「同一会话连续慢」计数需要的 Redis 能力（可选接口）。
// 由 repository 层的 *tempUnschedCache 实现，通过类型断言接入，零 DI 改动；
// 断言失败时该规则静默不生效（fail-open，不影响账号级规则）。
type OpenAITextGuardSessionStreakCache interface {
	// RecordOpenAITextGuardSessionStreak 记录一次会话样本：
	// slow=true 连续计数 +1 并刷新 TTL，slow=false 清零。返回当前连续计数。
	RecordOpenAITextGuardSessionStreak(ctx context.Context, accountID int64, modelKey, sessionHash string, slow bool, ttlSeconds int) (int, error)
}

// ---------------------------------------------------------------------------
// 配置
// ---------------------------------------------------------------------------

type openAITextGuardFastSettings struct {
	Enabled         bool
	Lookback        time.Duration
	TTFT30          time.Duration
	TTFT30Count     int
	ColdInputTokens int
	ColdTTFT        time.Duration
	MaxSamples      int
}

type openAITextGuardSessionTripSettings struct {
	Enabled     bool
	DryRun      bool
	TTFT        time.Duration
	Consecutive int
	StreakTTL   time.Duration
}

type openAITextRateLimitGuardSettings struct {
	Enabled                      bool
	DryRun                       bool
	AccountAllowlist             []int64
	AccountDenylist              []int64
	ModelsMode                   string
	AllowPrefixes                []string
	DenyPrefixes                 []string
	DenyMode                     string
	Fast                         openAITextGuardFastSettings
	SessionTrip                  openAITextGuardSessionTripSettings
	HTTP429Enabled               bool
	HTTP429Cooldown              time.Duration
	Cooldown                     time.Duration
	MinCooldown                  time.Duration
	MaxCooldown                  time.Duration
	BackoffEnabled               bool
	BackoffFactor                float64
	BackoffReset                 time.Duration
	MaxConcurrentCooledPerModel  int
	MinAvailableAccountsPerModel int
}

var openAITextGuardDefaultDenyPrefixes = []string{
	"text-embedding-",
	"whisper-",
	"tts-",
	"gpt-4o-audio",
	"gpt-audio",
	"gpt-realtime",
	"dall-e-",
	"sora-",
	"omni-moderation",
}

func defaultOpenAITextRateLimitGuardSettings() openAITextRateLimitGuardSettings {
	return openAITextRateLimitGuardSettings{
		Enabled:      false,
		DryRun:       true,
		ModelsMode:   "text_default",
		DenyPrefixes: append([]string(nil), openAITextGuardDefaultDenyPrefixes...),
		DenyMode:     "merge",
		Fast: openAITextGuardFastSettings{
			Enabled:         true,
			Lookback:        10 * time.Minute,
			TTFT30:          30 * time.Second,
			TTFT30Count:     8,
			ColdInputTokens: 50000,
			ColdTTFT:        30 * time.Second,
			MaxSamples:      32,
		},
		SessionTrip: openAITextGuardSessionTripSettings{
			Enabled:     false,
			DryRun:      true,
			TTFT:        30 * time.Second,
			Consecutive: 3,
			StreakTTL:   15 * time.Minute,
		},
		HTTP429Enabled:               true,
		HTTP429Cooldown:              120 * time.Second,
		Cooldown:                     5 * time.Minute,
		MinCooldown:                  5 * time.Minute,
		MaxCooldown:                  10 * time.Minute,
		BackoffEnabled:               true,
		BackoffFactor:                2.0,
		BackoffReset:                 30 * time.Minute,
		MaxConcurrentCooledPerModel:  2,
		MinAvailableAccountsPerModel: 2,
	}
}

type openAITextGuardRawModels struct {
	Mode          *string   `json:"mode"`
	AllowPrefixes []string  `json:"allow_prefixes"`
	DenyPrefixes  *[]string `json:"deny_prefixes"`
	DenyMode      *string   `json:"deny_mode"`
}

type openAITextGuardRawFast struct {
	Enabled         *bool `json:"enabled"`
	LookbackSeconds *int  `json:"lookback_seconds"`
	TTFT30Ms        *int  `json:"ttft30_ms"`
	TTFT30Count     *int  `json:"ttft30_count"`
	ColdInputTokens *int  `json:"cold_input_tokens"`
	ColdTTFTMs      *int  `json:"cold_ttft_ms"`
	MaxSamples      *int  `json:"max_samples"`
}

type openAITextGuardRawHTTP429 struct {
	Enabled         *bool `json:"enabled"`
	CooldownSeconds *int  `json:"cooldown_seconds"`
}

type openAITextGuardRawBackoff struct {
	Enabled           *bool    `json:"enabled"`
	Factor            *float64 `json:"factor"`
	ResetAfterMinutes *int     `json:"reset_after_minutes"`
}

// openAITextGuardRawSessionTrip 是「同一会话连续慢 → 暂停该账号该模型」的配置。
// 与账号级 10 分钟×8 次规则并列，触发后走同一条 trip（同一套保护与冷却）。
type openAITextGuardRawSessionTrip struct {
	Enabled          *bool `json:"enabled"`
	DryRun           *bool `json:"dry_run"`
	TTFTMs           *int  `json:"ttft_ms"`
	Consecutive      *int  `json:"consecutive"`
	StreakTTLSeconds *int  `json:"streak_ttl_seconds"`
}

type openAITextGuardRawSettings struct {
	Enabled                      *bool                          `json:"enabled"`
	DryRun                       *bool                          `json:"dry_run"`
	AccountAllowlist             []int64                        `json:"account_allowlist"`
	AccountDenylist              []int64                        `json:"account_denylist"`
	Models                       *openAITextGuardRawModels      `json:"models"`
	Fast                         *openAITextGuardRawFast        `json:"fast"`
	SessionTrip                  *openAITextGuardRawSessionTrip `json:"session_trip"`
	HTTP429                      *openAITextGuardRawHTTP429     `json:"http429"`
	CooldownMinutes              *int                           `json:"cooldown_minutes"`
	MinCooldownMinutes           *int                           `json:"min_cooldown_minutes"`
	MaxCooldownMinutes           *int                           `json:"max_cooldown_minutes"`
	Backoff                      *openAITextGuardRawBackoff     `json:"backoff"`
	MaxConcurrentCooledPerModel  *int                           `json:"max_concurrent_cooled_per_model"`
	MinAvailableAccountsPerModel *int                           `json:"min_available_accounts_per_model"`
}

func openAITextGuardClampInt(value, minValue, maxValue int) int {
	if value < minValue {
		return minValue
	}
	if value > maxValue {
		return maxValue
	}
	return value
}

func openAITextGuardIntOr(value *int, fallback, minValue, maxValue int) int {
	if value == nil {
		return fallback
	}
	return openAITextGuardClampInt(*value, minValue, maxValue)
}

func openAITextGuardBoolOr(value *bool, fallback bool) bool {
	if value == nil {
		return fallback
	}
	return *value
}

func openAITextGuardFloatOr(value *float64, fallback, minValue, maxValue float64) float64 {
	if value == nil || math.IsNaN(*value) || math.IsInf(*value, 0) {
		return fallback
	}
	if *value < minValue {
		return minValue
	}
	if *value > maxValue {
		return maxValue
	}
	return *value
}

func openAITextGuardNormalizePrefixes(values []string) []string {
	out := make([]string, 0, len(values))
	seen := make(map[string]struct{}, len(values))
	for _, value := range values {
		normalized := strings.ToLower(strings.TrimSpace(value))
		if normalized == "" {
			continue
		}
		if _, ok := seen[normalized]; ok {
			continue
		}
		seen[normalized] = struct{}{}
		out = append(out, normalized)
	}
	return out
}

// parseOpenAITextRateLimitGuardSettings 解析 Redis 配置；raw 为空返回内置默认。
// JSON 损坏返回默认值 + error（调用方按 fail-open 处理并打日志）。
// 合并语义：缺省字段用默认值；models.deny_prefixes 为 null/缺省时用内置默认，
// 显式数组默认与内置默认合并，只有 deny_mode=replace 才整体替换。
func parseOpenAITextRateLimitGuardSettings(raw string) (openAITextRateLimitGuardSettings, error) {
	cfg := defaultOpenAITextRateLimitGuardSettings()
	if strings.TrimSpace(raw) == "" {
		return cfg, nil
	}
	var parsed openAITextGuardRawSettings
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		return defaultOpenAITextRateLimitGuardSettings(), err
	}

	cfg.Enabled = openAITextGuardBoolOr(parsed.Enabled, cfg.Enabled)
	cfg.DryRun = openAITextGuardBoolOr(parsed.DryRun, cfg.DryRun)
	cfg.AccountAllowlist = append([]int64(nil), parsed.AccountAllowlist...)
	cfg.AccountDenylist = append([]int64(nil), parsed.AccountDenylist...)

	if models := parsed.Models; models != nil {
		if models.Mode != nil {
			switch strings.ToLower(strings.TrimSpace(*models.Mode)) {
			case "allowlist":
				cfg.ModelsMode = "allowlist"
			default:
				cfg.ModelsMode = "text_default"
			}
		}
		cfg.AllowPrefixes = openAITextGuardNormalizePrefixes(models.AllowPrefixes)
		if models.DenyMode != nil {
			cfg.DenyMode = strings.ToLower(strings.TrimSpace(*models.DenyMode))
		}
		if models.DenyPrefixes != nil {
			explicit := openAITextGuardNormalizePrefixes(*models.DenyPrefixes)
			if cfg.DenyMode == "replace" {
				cfg.DenyPrefixes = explicit
			} else {
				cfg.DenyPrefixes = openAITextGuardNormalizePrefixes(append(append([]string(nil), openAITextGuardDefaultDenyPrefixes...), explicit...))
			}
		}
	}

	if fast := parsed.Fast; fast != nil {
		cfg.Fast.Enabled = openAITextGuardBoolOr(fast.Enabled, cfg.Fast.Enabled)
		cfg.Fast.Lookback = time.Duration(openAITextGuardIntOr(fast.LookbackSeconds, int(cfg.Fast.Lookback.Seconds()), 60, 3600)) * time.Second
		cfg.Fast.TTFT30 = time.Duration(openAITextGuardIntOr(fast.TTFT30Ms, int(cfg.Fast.TTFT30.Milliseconds()), 1000, 600000)) * time.Millisecond
		cfg.Fast.TTFT30Count = openAITextGuardIntOr(fast.TTFT30Count, cfg.Fast.TTFT30Count, 1, 256)
		cfg.Fast.ColdInputTokens = openAITextGuardIntOr(fast.ColdInputTokens, cfg.Fast.ColdInputTokens, 0, 10000000)
		cfg.Fast.ColdTTFT = time.Duration(openAITextGuardIntOr(fast.ColdTTFTMs, int(cfg.Fast.ColdTTFT.Milliseconds()), 0, 600000)) * time.Millisecond
		cfg.Fast.MaxSamples = openAITextGuardIntOr(fast.MaxSamples, cfg.Fast.MaxSamples, 8, 256)
		if cfg.Fast.MaxSamples < cfg.Fast.TTFT30Count {
			cfg.Fast.MaxSamples = cfg.Fast.TTFT30Count
		}
	}

	if http429 := parsed.HTTP429; http429 != nil {
		cfg.HTTP429Enabled = openAITextGuardBoolOr(http429.Enabled, cfg.HTTP429Enabled)
		cfg.HTTP429Cooldown = time.Duration(openAITextGuardIntOr(http429.CooldownSeconds, int(cfg.HTTP429Cooldown.Seconds()), 1, 7200)) * time.Second
	}

	if sessionTrip := parsed.SessionTrip; sessionTrip != nil {
		cfg.SessionTrip.Enabled = openAITextGuardBoolOr(sessionTrip.Enabled, cfg.SessionTrip.Enabled)
		cfg.SessionTrip.DryRun = openAITextGuardBoolOr(sessionTrip.DryRun, cfg.SessionTrip.DryRun)
		cfg.SessionTrip.TTFT = time.Duration(openAITextGuardIntOr(sessionTrip.TTFTMs, int(cfg.SessionTrip.TTFT.Milliseconds()), 1000, 600000)) * time.Millisecond
		cfg.SessionTrip.Consecutive = openAITextGuardIntOr(sessionTrip.Consecutive, cfg.SessionTrip.Consecutive, 1, 64)
		cfg.SessionTrip.StreakTTL = time.Duration(openAITextGuardIntOr(sessionTrip.StreakTTLSeconds, int(cfg.SessionTrip.StreakTTL.Seconds()), 60, 86400)) * time.Second
	}

	cfg.Cooldown = time.Duration(openAITextGuardIntOr(parsed.CooldownMinutes, int(cfg.Cooldown.Minutes()), 1, 1440)) * time.Minute
	cfg.MinCooldown = time.Duration(openAITextGuardIntOr(parsed.MinCooldownMinutes, int(cfg.MinCooldown.Minutes()), 1, 1440)) * time.Minute
	cfg.MaxCooldown = time.Duration(openAITextGuardIntOr(parsed.MaxCooldownMinutes, int(cfg.MaxCooldown.Minutes()), 1, 1440)) * time.Minute
	if cfg.MaxCooldown < cfg.MinCooldown {
		cfg.MaxCooldown = cfg.MinCooldown
	}
	if cfg.Cooldown < cfg.MinCooldown {
		cfg.Cooldown = cfg.MinCooldown
	}
	if cfg.Cooldown > cfg.MaxCooldown {
		cfg.Cooldown = cfg.MaxCooldown
	}

	if backoff := parsed.Backoff; backoff != nil {
		cfg.BackoffEnabled = openAITextGuardBoolOr(backoff.Enabled, cfg.BackoffEnabled)
		cfg.BackoffFactor = openAITextGuardFloatOr(backoff.Factor, cfg.BackoffFactor, 1, 10)
		cfg.BackoffReset = time.Duration(openAITextGuardIntOr(backoff.ResetAfterMinutes, int(cfg.BackoffReset.Minutes()), 1, 1440)) * time.Minute
	}

	cfg.MaxConcurrentCooledPerModel = openAITextGuardIntOr(parsed.MaxConcurrentCooledPerModel, cfg.MaxConcurrentCooledPerModel, 1, 64)
	cfg.MinAvailableAccountsPerModel = openAITextGuardIntOr(parsed.MinAvailableAccountsPerModel, cfg.MinAvailableAccountsPerModel, 0, 100)
	return cfg, nil
}

// ---------------------------------------------------------------------------
// 纯函数：文本模型判定 / 触发判定 / 冷却时长
// ---------------------------------------------------------------------------

// isOpenAITextModelForRateLimitGuard 是「文本模型」的唯一判定入口（429 与 TTFT 共用）。
// 硬 deny（图片、Spark）不可被配置清除；软 deny 默认合并内置前缀；
// mode=allowlist 时必须命中 allow_prefixes。
func isOpenAITextModelForRateLimitGuard(model string, cfg openAITextRateLimitGuardSettings) bool {
	normalized := strings.ToLower(strings.TrimSpace(model))
	if normalized == "" || len(normalized) > 512 {
		return false
	}
	if isOpenAIImageGenerationModel(normalized) || isCodexSparkModel(normalized) {
		return false
	}
	for _, prefix := range cfg.DenyPrefixes {
		if strings.HasPrefix(normalized, prefix) {
			return false
		}
	}
	if cfg.ModelsMode == "allowlist" {
		for _, prefix := range cfg.AllowPrefixes {
			if normalized == prefix || strings.HasPrefix(normalized, prefix) {
				return true
			}
		}
		return false
	}
	return true
}

// openAITextGuardAccountDenied：denylist 内的账号既不记录样本也不参与判定。
func openAITextGuardAccountDenied(cfg openAITextRateLimitGuardSettings, accountID int64) bool {
	for _, id := range cfg.AccountDenylist {
		if id == accountID {
			return true
		}
	}
	return false
}

// openAITextGuardAccountAllowed：是否对该账号做判定/暂停。
// allowlist 只门控「判定与暂停」，不门控「记录样本」（样本用于近期观测，开销很小；
// 白名单外账号不会触发暂停）。
func openAITextGuardAccountAllowed(cfg openAITextRateLimitGuardSettings, accountID int64) bool {
	if openAITextGuardAccountDenied(cfg, accountID) {
		return false
	}
	if len(cfg.AccountAllowlist) == 0 {
		return true
	}
	for _, id := range cfg.AccountAllowlist {
		if id == accountID {
			return true
		}
	}
	return false
}

func openAITextGuardMode(cfg openAITextRateLimitGuardSettings) string {
	if cfg.DryRun {
		return openAITextGuardModeDryRun
	}
	return openAITextGuardModeLive
}

type openAITextGuardTriggerParams struct {
	TTFT30Ms    int
	TTFT30Count int
	ColdTTFTMs  int
}

func openAITextGuardTriggerParamsFor(cfg openAITextRateLimitGuardSettings) openAITextGuardTriggerParams {
	return openAITextGuardTriggerParams{
		TTFT30Ms:    int(cfg.Fast.TTFT30.Milliseconds()),
		TTFT30Count: cfg.Fast.TTFT30Count,
		ColdTTFTMs:  int(cfg.Fast.ColdTTFT.Milliseconds()),
	}
}

// openAITextGuardSampleIsSlow30 返回一条样本是否计入 30s 阈值。
//   - 失败/超时样本计入；
//   - 冷启动样本（无缓存且大上下文）只有在首字 ≥ cold_ttft_ms 时才计入，避免恢复后第一跳误判；
//   - 普通样本按实际首字延迟与阈值的 ≥ 比较计入。
func openAITextGuardSampleIsSlow30(sample OpenAITextGuardSample, params openAITextGuardTriggerParams) bool {
	if sample.Bad {
		return true
	}
	if sample.Cold {
		if params.ColdTTFTMs <= 0 || sample.TTFTMs < params.ColdTTFTMs {
			return false
		}
	}
	return sample.TTFTMs >= params.TTFT30Ms
}

type openAITextGuardTriggerDecision struct {
	Trip         bool
	Reason       string
	SlowSamples  int
	TotalSamples int
	Slow30       int
}

// evaluateOpenAITextGuardTrigger 是 v2 触发判定的纯函数核心（在线与离线回放共用）。
// own 必须按 EventMs 升序，且已过滤掉 lookback 之外与 ignore_before 之前的样本。
//
// 唯一规则：lookback 窗口内，首字 ≥ ttft30_ms（或失败/超时）的样本计数 ≥ ttft30_count
// （默认 8）→ 触发。20s 规则已按用户要求废除，不再有 Slow20/TTFT20 字段。
func evaluateOpenAITextGuardTrigger(own []OpenAITextGuardSample, params openAITextGuardTriggerParams) openAITextGuardTriggerDecision {
	decision := openAITextGuardTriggerDecision{TotalSamples: len(own)}
	for _, sample := range own {
		if openAITextGuardSampleIsSlow30(sample, params) {
			decision.Slow30++
		}
	}
	if params.TTFT30Count > 0 && decision.Slow30 >= params.TTFT30Count {
		decision.Trip = true
		decision.Reason = "ttft30_count"
		decision.SlowSamples = decision.Slow30
	}
	return decision
}

// openAITextGuardCooldownFor 计算第 trips 次暂停的冷却时长（指数退避 + 夹取）。
func openAITextGuardCooldownFor(cfg openAITextRateLimitGuardSettings, trips int) time.Duration {
	cooldown := cfg.Cooldown
	if cfg.BackoffEnabled && trips > 1 {
		cooldown = time.Duration(float64(cfg.Cooldown) * math.Pow(cfg.BackoffFactor, float64(trips-1)))
	}
	if cooldown < cfg.MinCooldown {
		cooldown = cfg.MinCooldown
	}
	if cooldown > cfg.MaxCooldown {
		cooldown = cfg.MaxCooldown
	}
	return cooldown
}

// openAITextGuardNextTrips 返回本次暂停应记的 trips 计数（含退避重置）。
// 只有当账号从上一次冷却结束后已连续健康满 BackoffReset 时才清零，
// 避免冷却期本身耗掉重置窗口而让退避失效（否则会在事故窗口内反复抖动）。
func openAITextGuardNextTrips(state OpenAITextGuardState, nowMs int64, cfg openAITextRateLimitGuardSettings) int {
	recoveredAt := state.CooldownUntilMs
	if recoveredAt > 0 {
		if nowMs-recoveredAt >= cfg.BackoffReset.Milliseconds() {
			return 1
		}
		return state.Trips + 1
	}
	if state.LastTripMs > 0 && nowMs-state.LastTripMs >= cfg.BackoffReset.Milliseconds() {
		return 1
	}
	return state.Trips + 1
}

// ---------------------------------------------------------------------------
// 运行时：配置缓存 / 队列 / worker / trip
// ---------------------------------------------------------------------------

type openAITextGuardEvent struct {
	accountID       int64
	model           string
	eventMs         int64
	ttftMs          int
	inputTokens     int
	cacheReadTokens int
	bad             bool
	// sessionHash 是粘性会话哈希（xxhash，deriveOpenAISessionHashes 的 currentHash）。
	// 为空表示该请求没有显式会话标识，不参与「同一会话连续慢」判定。
	sessionHash string
	rl          *RateLimitService
}

type openAITextGuardCacheHolder struct {
	cache OpenAITextRateLimitGuardCache
}

type openAITextGuardRuntime struct {
	once  sync.Once
	queue chan openAITextGuardEvent

	cfgMu    sync.Mutex
	cfg      openAITextRateLimitGuardSettings
	cfgAt    time.Time
	cfgValid bool

	cache             atomic.Value // *openAITextGuardCacheHolder
	dropped           atomic.Uint64
	lastCacheErrLogNs atomic.Int64
}

var openAITextGuard = &openAITextGuardRuntime{}

func (rt *openAITextGuardRuntime) registeredCache() OpenAITextRateLimitGuardCache {
	holder, _ := rt.cache.Load().(*openAITextGuardCacheHolder)
	if holder == nil {
		return nil
	}
	return holder.cache
}

func openAITextGuardCacheFor(rl *RateLimitService) OpenAITextRateLimitGuardCache {
	if rl == nil {
		return nil
	}
	cache, ok := rl.tempUnschedCache.(OpenAITextRateLimitGuardCache)
	if !ok || cache == nil {
		return nil
	}
	rt := openAITextGuard
	if rt.registeredCache() != cache {
		rt.cache.Store(&openAITextGuardCacheHolder{cache: cache})
	}
	return cache
}

func (rt *openAITextGuardRuntime) logCacheError(op string, err error) {
	if err == nil {
		return
	}
	now := time.Now().UnixNano()
	last := rt.lastCacheErrLogNs.Load()
	if now-last < int64(30*time.Second) {
		return
	}
	if !rt.lastCacheErrLogNs.CompareAndSwap(last, now) {
		return
	}
	slog.Warn("openai_text_guard_cache_error", "op", op, "error", err)
}

// settings 读取配置（进程内 30s 缓存）。Redis 不可用时沿用上一次有效配置，
// 首次即失败则返回内置默认（关闭）。
func (rt *openAITextGuardRuntime) settings(ctx context.Context) openAITextRateLimitGuardSettings {
	rt.cfgMu.Lock()
	defer rt.cfgMu.Unlock()
	now := time.Now()
	if rt.cfgValid && now.Sub(rt.cfgAt) < openAITextGuardConfigTTL {
		return rt.cfg
	}
	cache := rt.registeredCache()
	if cache == nil {
		return defaultOpenAITextRateLimitGuardSettings()
	}
	fetchCtx, cancel := context.WithTimeout(ctx, openAITextGuardConfigTimeout)
	raw, err := cache.GetOpenAITextGuardConfig(fetchCtx)
	cancel()
	if err != nil {
		rt.logCacheError("get_config", err)
		if rt.cfgValid {
			return rt.cfg
		}
		return defaultOpenAITextRateLimitGuardSettings()
	}
	cfg, parseErr := parseOpenAITextRateLimitGuardSettings(raw)
	if parseErr != nil {
		slog.Warn("openai_text_guard_config_invalid", "error", parseErr)
	}
	rt.cfg, rt.cfgAt, rt.cfgValid = cfg, now, true
	return cfg
}

func (rt *openAITextGuardRuntime) enqueue(event openAITextGuardEvent) {
	rt.once.Do(func() {
		rt.queue = make(chan openAITextGuardEvent, openAITextGuardQueueSize)
		go rt.run()
	})
	select {
	case rt.queue <- event:
	default:
		if dropped := rt.dropped.Add(1); dropped%100 == 1 {
			slog.Warn("openai_text_guard_sample_dropped", "dropped", dropped)
		}
	}
}

func (rt *openAITextGuardRuntime) run() {
	for event := range rt.queue {
		rt.process(event)
	}
}

// loadState 读取/初始化状态。
//   - 新 pair：写入初始 state（guard_mode=当前模式），并继续用当前样本评估（首条样本不丢）；
//   - dry_run↔live 切换：重置 state、IgnoreBeforeMs=now，并让调用方跳过本轮评估；
//   - 其余：原样返回。
func (rt *openAITextGuardRuntime) loadState(ctx context.Context, cache OpenAITextRateLimitGuardCache, accountID int64, model, mode string, nowMs int64) (OpenAITextGuardState, bool, error) {
	state, found, err := cache.GetOpenAITextGuardState(ctx, accountID, model)
	if err != nil {
		return OpenAITextGuardState{}, false, err
	}
	if !found {
		state = OpenAITextGuardState{GuardMode: mode}
		if err := cache.SetOpenAITextGuardState(ctx, accountID, model, state, openAITextGuardStateTTLSeconds); err != nil {
			return OpenAITextGuardState{}, false, err
		}
		return state, false, nil
	}
	if state.GuardMode != mode {
		state = OpenAITextGuardState{GuardMode: mode, IgnoreBeforeMs: nowMs}
		if err := cache.SetOpenAITextGuardState(ctx, accountID, model, state, openAITextGuardStateTTLSeconds); err != nil {
			return OpenAITextGuardState{}, false, err
		}
		return state, true, nil
	}
	return state, false, nil
}

// loadStateForTrip 用于 429 快速通道：新 pair 直接继续（429 是确定性信号，不能因为
// 没有既有状态就丢掉），只有 dry_run↔live 切换才重置并跳过本轮。
func (rt *openAITextGuardRuntime) loadStateForTrip(ctx context.Context, cache OpenAITextRateLimitGuardCache, accountID int64, model, mode string, nowMs int64) (OpenAITextGuardState, bool, error) {
	state, found, err := cache.GetOpenAITextGuardState(ctx, accountID, model)
	if err != nil {
		return OpenAITextGuardState{}, false, err
	}
	if found && state.GuardMode != mode {
		return OpenAITextGuardState{GuardMode: mode, IgnoreBeforeMs: nowMs}, true, nil
	}
	if !found {
		return OpenAITextGuardState{GuardMode: mode}, false, nil
	}
	return state, false, nil
}

func (rt *openAITextGuardRuntime) process(event openAITextGuardEvent) {
	if event.rl == nil || event.accountID <= 0 || strings.TrimSpace(event.model) == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), openAITextGuardRedisTimeout)
	defer cancel()

	// 先注册缓存再读配置：配置本身存放在 Redis，未注册缓存时 settings() 只会返回
	// 内置默认（关闭），守卫将永远无法被启用。
	cache := openAITextGuardCacheFor(event.rl)
	if cache == nil {
		return
	}
	cfg := rt.settings(ctx)
	if !cfg.Enabled || !cfg.Fast.Enabled {
		return
	}
	if openAITextGuardAccountDenied(cfg, event.accountID) {
		return
	}
	if !isOpenAITextModelForRateLimitGuard(event.model, cfg) {
		return
	}

	now := time.Now()
	nowMs := now.UnixMilli()
	sample := OpenAITextGuardSample{EventMs: event.eventMs, TTFTMs: event.ttftMs, Bad: event.bad}
	if !event.bad {
		sample.Cold = event.cacheReadTokens <= 0 && event.inputTokens >= cfg.Fast.ColdInputTokens
	}
	if err := cache.RecordOpenAITextGuardSample(ctx, event.accountID, event.model, sample, int(cfg.Fast.Lookback.Seconds()), cfg.Fast.MaxSamples, openAITextGuardSampleTTLSeconds); err != nil {
		rt.logCacheError("record_sample", err)
		return
	}
	if err := cache.RegisterOpenAITextGuardAccountModel(ctx, event.accountID, event.model, openAITextGuardAccountModelsTTLSecond); err != nil {
		rt.logCacheError("register_account_model", err)
	}

	if !openAITextGuardAccountAllowed(cfg, event.accountID) {
		// 样本已记录，但白名单外的账号不做判定。
		return
	}

	state, skip, err := rt.loadState(ctx, cache, event.accountID, event.model, openAITextGuardMode(cfg), nowMs)
	if err != nil {
		rt.logCacheError("state", err)
		return
	}
	if skip {
		return
	}
	if nowMs < state.CooldownUntilMs {
		return
	}

	params := openAITextGuardTriggerParamsFor(cfg)
	sinceMs := nowMs - cfg.Fast.Lookback.Milliseconds()
	if state.IgnoreBeforeMs+1 > sinceMs {
		sinceMs = state.IgnoreBeforeMs + 1
	}
	own, err := cache.ListOpenAITextGuardSamples(ctx, event.accountID, event.model, sinceMs, cfg.Fast.MaxSamples)
	if err != nil {
		rt.logCacheError("list_samples", err)
		return
	}
	decision := evaluateOpenAITextGuardTrigger(own, params)
	source := "ttft"
	dryRun := cfg.DryRun
	if !decision.Trip {
		// 账号级规则未命中时，再看「同一会话连续慢」规则。
		if sessionDecision, ok := rt.evaluateSessionTrip(ctx, cache, event, cfg, sample); ok && sessionDecision.Trip {
			decision = sessionDecision
			source = "session"
			dryRun = cfg.DryRun || cfg.SessionTrip.DryRun
		}
	}
	if !decision.Trip {
		return
	}

	if dryRun {
		slog.Info("openai_text_guard_would_trip",
			"account_id", event.accountID,
			"model", event.model,
			"source", source,
			"reason", decision.Reason,
			"slow_samples", decision.SlowSamples,
			"total_samples", decision.TotalSamples,
			"slow30", decision.Slow30,
			"dry_run", true,
		)
		return
	}

	cooldown := openAITextGuardCooldownFor(cfg, openAITextGuardNextTrips(state, nowMs, cfg))
	if rt.trip(ctx, cache, event.rl, event.accountID, event.model, cfg, state, now, cooldown, source, true, decision) && source == "session" {
		// 触发成功后清空该会话的连续计数，避免冷却结束后第一条慢样本立刻再次触发。
		if streakCache, ok := cache.(OpenAITextGuardSessionStreakCache); ok && streakCache != nil {
			if _, err := streakCache.RecordOpenAITextGuardSessionStreak(ctx, event.accountID, event.model, event.sessionHash, false, int(cfg.SessionTrip.StreakTTL.Seconds())); err != nil {
				rt.logCacheError("session_streak_reset", err)
			}
		}
	}
}

// openAITextGuardSessionSlow 判定一条会话样本是否计入「连续慢」计数。
// ignore=true 表示冷启动豁免样本：既不 +1 也不清零，避免换账号后的第一跳被误判。
func openAITextGuardSessionSlow(sample OpenAITextGuardSample, cfg openAITextRateLimitGuardSettings) (slow bool, ignore bool) {
	if sample.Cold && cfg.Fast.ColdTTFT > 0 && int64(sample.TTFTMs) < cfg.Fast.ColdTTFT.Milliseconds() {
		return false, true
	}
	return int64(sample.TTFTMs) >= cfg.SessionTrip.TTFT.Milliseconds(), false
}

// evaluateSessionTrip 更新「同一会话连续慢」计数并给出判定。
// 返回 ok=false 表示未启用、无会话标识、缓存不支持或本次样本被豁免，本次不参与判定。
// 命中时返回的判定与账号级规则共用同一条 trip（最低可用账号保护、冷却槽上限、退避都生效）。
func (rt *openAITextGuardRuntime) evaluateSessionTrip(
	ctx context.Context,
	cache OpenAITextRateLimitGuardCache,
	event openAITextGuardEvent,
	cfg openAITextRateLimitGuardSettings,
	sample OpenAITextGuardSample,
) (openAITextGuardTriggerDecision, bool) {
	if !cfg.SessionTrip.Enabled || event.bad || strings.TrimSpace(event.sessionHash) == "" {
		return openAITextGuardTriggerDecision{}, false
	}
	streakCache, ok := cache.(OpenAITextGuardSessionStreakCache)
	if !ok || streakCache == nil {
		return openAITextGuardTriggerDecision{}, false
	}
	slow, ignore := openAITextGuardSessionSlow(sample, cfg)
	if ignore {
		return openAITextGuardTriggerDecision{}, false
	}
	streak, err := streakCache.RecordOpenAITextGuardSessionStreak(ctx, event.accountID, event.model, event.sessionHash, slow, int(cfg.SessionTrip.StreakTTL.Seconds()))
	if err != nil {
		rt.logCacheError("session_streak", err)
		return openAITextGuardTriggerDecision{}, false
	}
	if streak < cfg.SessionTrip.Consecutive {
		return openAITextGuardTriggerDecision{}, false
	}
	return openAITextGuardTriggerDecision{
		Trip:         true,
		Reason:       "session_streak",
		SlowSamples:  streak,
		TotalSamples: streak,
		Slow30:       streak,
	}, true
}

// trip 执行一次暂停：cooled 并发上限 → tripped 去重 → state 更新 → 原子写模型级冷却。
// 任一步失败都按本次 attempt 归属回滚，不留下抑制后续判定的残留状态。
func (rt *openAITextGuardRuntime) trip(
	ctx context.Context,
	cache OpenAITextRateLimitGuardCache,
	rl *RateLimitService,
	accountID int64,
	model string,
	cfg openAITextRateLimitGuardSettings,
	state OpenAITextGuardState,
	now time.Time,
	cooldown time.Duration,
	source string,
	countTrip bool,
	decision openAITextGuardTriggerDecision,
) bool {
	nowMs := now.UnixMilli()
	until := now.Add(cooldown)
	untilMs := until.UnixMilli()

	if cfg.MinAvailableAccountsPerModel > 0 {
		if counter, ok := rl.accountRepo.(openAITextGuardSchedulableCounter); ok {
			availCtx, cancel := context.WithTimeout(context.Background(), openAITextGuardDBTimeout)
			available, err := counter.CountOpenAITextGuardSchedulableAccounts(availCtx, model)
			cancel()
			if err != nil {
				slog.Warn("openai_text_guard_availability_check_failed", "account_id", accountID, "model", model, "error", err)
				return false
			}
			if available-1 < cfg.MinAvailableAccountsPerModel {
				slog.Info("openai_text_guard_skipped", "reason", "min_available_accounts", "account_id", accountID, "model", model,
					"available", available, "min_available", cfg.MinAvailableAccountsPerModel)
				return false
			}
		}
	}

	slot, err := cache.ReserveOpenAITextGuardCooledSlot(ctx, model, accountID, untilMs, nowMs, cfg.MaxConcurrentCooledPerModel)
	if err != nil {
		rt.logCacheError("reserve_cooled_slot", err)
		return false
	}
	if slot == 0 {
		slog.Info("openai_text_guard_skipped", "reason", "cooled_cap", "account_id", accountID, "model", model)
		return false
	}
	release := func() {
		if slot != 1 {
			return
		}
		if releaseErr := cache.ReleaseOpenAITextGuardCooledSlot(ctx, model, accountID); releaseErr != nil {
			rt.logCacheError("release_cooled_slot", releaseErr)
		}
	}

	tripped, err := cache.TrySetOpenAITextGuardTripped(ctx, accountID, model, untilMs, int(cooldown.Seconds())+60)
	if err != nil {
		rt.logCacheError("set_tripped", err)
		release()
		return false
	}
	if !tripped {
		release()
		return false
	}
	rollback := func() {
		if delErr := cache.DeleteOpenAITextGuardTripped(ctx, accountID, model); delErr != nil {
			rt.logCacheError("delete_tripped", delErr)
		}
		release()
	}

	next := state
	next.GuardMode = openAITextGuardMode(cfg)
	next.LastTripMs = nowMs
	next.CooldownUntilMs = untilMs
	next.IgnoreBeforeMs = nowMs
	if countTrip {
		next.Trips = openAITextGuardNextTrips(state, nowMs, cfg)
	}
	if err := cache.SetOpenAITextGuardState(ctx, accountID, model, next, openAITextGuardStateTTLSeconds); err != nil {
		rt.logCacheError("set_state", err)
		rollback()
		return false
	}

	if rl.accountRepo == nil {
		slog.Warn("openai_text_guard_write_failed", "account_id", accountID, "model", model, "reason", "account_repo_unavailable")
		rollback()
		return false
	}
	dbCtx, cancel := context.WithTimeout(context.Background(), openAITextGuardDBTimeout)
	defer cancel()
	if writer, ok := rl.accountRepo.(openAIModelRateLimitIfLaterWriter); ok {
		if _, err := writer.SetModelRateLimitIfLater(dbCtx, accountID, model, until, openAITextRateLimitGuardReason); err != nil {
			slog.Warn("openai_text_guard_write_failed", "account_id", accountID, "model", model, "error", err)
			rollback()
			return false
		}
	} else {
		slog.Warn("openai_text_guard_degraded", "reason", "atomic_writer_unavailable", "account_id", accountID, "model", model)
		if err := rl.accountRepo.SetModelRateLimit(dbCtx, accountID, model, until, openAITextRateLimitGuardReason); err != nil {
			slog.Warn("openai_text_guard_write_failed", "account_id", accountID, "model", model, "error", err)
			rollback()
			return false
		}
	}

	slog.Warn("openai_text_guard_tripped",
		"account_id", accountID,
		"model", model,
		"source", source,
		"reason", decision.Reason,
		"slow_samples", decision.SlowSamples,
		"total_samples", decision.TotalSamples,
		"slow30", decision.Slow30,
		"cooldown_minutes", cooldown.Minutes(),
		"trips", next.Trips,
		"until", until.UTC().Format(time.RFC3339),
	)
	return true
}

// ---------------------------------------------------------------------------
// Hooks（每个既有文件只加 1 行）
// ---------------------------------------------------------------------------

func openAITextGuardEventModel(account *Account, requestedModel string) string {
	if account == nil {
		return ""
	}
	return canonicalOpenAIAccountSchedulingModel(account, requestedModel)
}

// observeOpenAITextRateLimitUsage 记录一次成功请求的样本（RecordUsage hook）。
// 请求路径上只做常量级判断与入队，不访问 Redis。
func (s *OpenAIGatewayService) observeOpenAITextRateLimitUsage(account *Account, result *OpenAIForwardResult, sessionID string) {
	if s == nil || s.rateLimitService == nil || account == nil || result == nil {
		return
	}
	if !account.IsOpenAI() || account.IsShadow() {
		return
	}
	if s.smartReplacesLegacyForAccount(account) {
		return
	}
	if account.IsPoolMode() && !account.IsCustomErrorCodesEnabled() {
		return
	}
	if result.FirstTokenMs == nil || *result.FirstTokenMs <= 0 {
		return
	}
	model := openAITextGuardEventModel(account, result.Model)
	if model == "" {
		return
	}
	// 与调度器粘性会话同一个哈希（xxhash currentHash），保证按会话维度计数一致。
	sessionHash := ""
	if trimmed := strings.TrimSpace(sessionID); trimmed != "" {
		sessionHash, _ = deriveOpenAISessionHashes(trimmed)
	}
	openAITextGuard.enqueue(openAITextGuardEvent{
		accountID:       account.ID,
		model:           model,
		eventMs:         time.Now().UnixMilli(),
		ttftMs:          *result.FirstTokenMs,
		inputTokens:     result.Usage.InputTokens,
		cacheReadTokens: result.Usage.CacheReadInputTokens,
		sessionHash:     sessionHash,
		rl:              s.rateLimitService,
	})
}

// observeOpenAITextRateLimitOutcome 记录一次失败/超时样本
// （ReportOpenAIAccountScheduleResult hook，仅 success=false 时调用）。
func (s *OpenAIGatewayService) observeOpenAITextRateLimitOutcome(account *Account, model string) {
	if s == nil || s.rateLimitService == nil || account == nil {
		return
	}
	if !account.IsOpenAI() || account.IsShadow() {
		return
	}
	if s.smartReplacesLegacyForAccount(account) {
		return
	}
	if account.IsPoolMode() && !account.IsCustomErrorCodesEnabled() {
		return
	}
	model = strings.TrimSpace(model)
	if model == "" {
		return
	}
	openAITextGuard.enqueue(openAITextGuardEvent{
		accountID: account.ID,
		model:     model,
		eventMs:   time.Now().UnixMilli(),
		bad:       true,
		rl:        s.rateLimitService,
	})
}

// observeOpenAITextRateLimit429 是 429 快速通道（handleOpenAIAccountUpstreamError hook）。
//
// 只在「API-key 账号 + 文本模型 + 响应没有任何重置信息」时写模型级冷却：
//   - OAuth/SetupToken 一律不写，保留既有 2 分钟同账号自愈窗口；
//   - 带 x-codex-* 或 body resets_at 的不写，既有 handle429 已持久化账号级；
//   - 池模式（未启用自定义错误码）、自定义错误码不含 429、错误透传等路径不写。
//
// 只使用只读判断，不调用 openAIOAuth429RetryWindowActive 等带副作用的 helper。
func (s *OpenAIGatewayService) observeOpenAITextRateLimit429(ctx context.Context, account *Account, canonicalModel []string, headers http.Header, responseBody []byte) {
	if s == nil || s.rateLimitService == nil || account == nil {
		return
	}
	if !account.IsOpenAI() || account.IsShadow() || isOpenAIOAuthAccount(account) {
		return
	}
	if s.smartReplacesLegacyForAccount(account) {
		return
	}
	if !account.ShouldHandleErrorCode(http.StatusTooManyRequests) {
		return
	}
	if account.IsPoolMode() && !account.IsCustomErrorCodesEnabled() {
		return
	}
	model := openAITextGuardEventModel(account, firstRequestedModel(canonicalModel))
	if model == "" {
		return
	}
	rl := s.rateLimitService
	if rl.calculateOpenAI429ResetTime(headers) != nil || parseOpenAIRateLimitResetTime(responseBody) != nil {
		return
	}

	rt := openAITextGuard
	cache := openAITextGuardCacheFor(rl)
	if cache == nil {
		return
	}
	cfgCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), openAITextGuardConfigTimeout)
	cfg := rt.settings(cfgCtx)
	cancel()
	if !cfg.Enabled || !cfg.HTTP429Enabled {
		return
	}
	if !openAITextGuardAccountAllowed(cfg, account.ID) || !isOpenAITextModelForRateLimitGuard(model, cfg) {
		return
	}

	now := time.Now()
	cooldown := cfg.HTTP429Cooldown
	if retryAt := parseRetryAfterResetTime(headers, now); retryAt != nil {
		if wait := retryAt.Sub(now); wait > cooldown {
			cooldown = wait
		}
	}
	if cooldown > cfg.MaxCooldown {
		cooldown = cfg.MaxCooldown
	}
	decision := openAITextGuardTriggerDecision{Reason: "http429"}
	if cfg.DryRun {
		slog.Info("openai_text_guard_would_trip", "account_id", account.ID, "model", model, "reason", "http429", "dry_run", true)
		return
	}

	redisCtx, redisCancel := context.WithTimeout(context.WithoutCancel(ctx), openAITextGuardRedisTimeout)
	defer redisCancel()
	state, reset, err := rt.loadStateForTrip(redisCtx, cache, account.ID, model, openAITextGuardMode(cfg), now.UnixMilli())
	if err != nil {
		rt.logCacheError("get_state", err)
		return
	}
	if reset {
		if err := cache.SetOpenAITextGuardState(redisCtx, account.ID, model, state, openAITextGuardStateTTLSeconds); err != nil {
			rt.logCacheError("set_state", err)
		}
		return
	}
	rt.trip(redisCtx, cache, rl, account.ID, model, cfg, state, now, cooldown, "http429", false, decision)
}

// runOpenAITextGuardAccountCleared 在管理员 clear-error 后清理守卫的 Redis 状态
// （ClearAccountError hook）。未注册缓存（该实例从未处理过 OpenAI 请求）时 no-op，
// 残留状态只影响再次判定，且都有 TTL，不影响调度。
func runOpenAITextGuardAccountCleared(ctx context.Context, accountID int64) {
	if accountID <= 0 {
		return
	}
	cache := openAITextGuard.registeredCache()
	if cache == nil {
		return
	}
	clearCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), openAITextGuardRedisTimeout)
	defer cancel()
	tokens, err := cache.ListOpenAITextGuardAccountModels(clearCtx, accountID)
	if err != nil {
		openAITextGuard.logCacheError("list_account_models", err)
		return
	}
	if err := cache.ClearOpenAITextGuardAccount(clearCtx, accountID, tokens); err != nil {
		openAITextGuard.logCacheError("clear_account", err)
	}
}

// openAITextGuardShouldCountFailure 判断一个失败结果是否应计入首字守卫的 bad 样本。
// 4xx/5xx 上游响应（含 429）由既有调度/429 机制负责，不再作为 TTFT 失败计数，
// 避免账号请求报错把最后两个兜底账号也推进冷却。真正的超时/网络错误（无状态码）仍计入。
func openAITextGuardShouldCountFailure(err error) bool {
	if err == nil {
		return true
	}
	var upstreamErr *UpstreamFailoverError
	if errors.As(err, &upstreamErr) && upstreamErr != nil && upstreamErr.StatusCode >= 400 && upstreamErr.StatusCode <= 599 {
		return false
	}
	return true
}
