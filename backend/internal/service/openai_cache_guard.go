package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// OpenAI 缓存命中守卫（v1）：按同一 session 的前 N 次请求判断账号是否持续拿不到缓存，
// 持续低缓存时把账号置为不可调度（accounts.schedulable=false），不自动恢复，需要人工
// 验证后手动开启调度。
//
// 设计要点：
//   - 只作用于指定分组（默认组 5「Codex(95%以上缓存)」），只处理 OpenAI 非影子账号的
//     文本模型；没有 session_id 的请求不参与判定。
//   - 默认按同一 (账号, 模型, session) 的前 10 次请求累计：
//         cache_read_tokens / (input_tokens + cache_read_tokens + cache_creation_tokens)
//     在第 10 次请求时低于 80% 则停止该账号调度。input_tokens 在这里是未命中缓存的
//     输入，因此分母是该会话前 10 次请求的总输入 token。
//   - 完全不产生缓存（该 session 前 10 次 cache_read_tokens 合计为 0）视为正常，任何
//     User-Agent 都一样，不按 UA 白名单/黑名单判断；如果存在缓存（合计 >0）但累计
//     命中率 <80%，则按低缓存处理。自定义 UA 与 AsyncOpenAI/Python 使用同一规则。
//   - 不新增数据库表/列：只复用既有的 accounts.schedulable 字段与 SetSchedulable 路径；
//     配置、会话计数、日志都走 Redis + 进程内运行时。Redis 故障 fail-open（不写 DB）。
//   - 默认 enabled=false、dry_run=true；dry_run 只累计会话并输出 would_stop 日志。
//
// 与 openai_text_ratelimit_guard.go（首字延迟守卫）相互独立：后者是模型级临时冷却、
// 到期自动恢复；本守卫是账号级停止调度、人工恢复。

const (
	openAICacheGuardQueueSize     = 256
	openAICacheGuardConfigTTL     = 30 * time.Second
	openAICacheGuardConfigTimeout = 200 * time.Millisecond
	openAICacheGuardRedisTimeout  = 2 * time.Second
	openAICacheGuardEvalTimeout   = 3 * time.Second
	openAICacheGuardDBTimeout     = 3 * time.Second

	openAICacheGuardDefaultGroupID = 5

	// openAICacheGuardModeSessionV1 是 v1 口径：按 (账号, 模型, 会话) 前 N 次累计判定，
	// 低于阈值直接停账号调度。
	openAICacheGuardModeSessionV1 = "session_v1"
	// openAICacheGuardModeAccountV2 是 v2 口径：账号级 warm 样本滑窗 + 二次确认，
	// 会话级判定只做观测告警，不再停号。
	openAICacheGuardModeAccountV2 = "account_v2"
)

// OpenAICacheGuardSessionSnapshot 是 Redis 中某个 session 的累计结果。
type OpenAICacheGuardSessionSnapshot struct {
	Count           int
	PromptTokens    int64
	CacheReadTokens int64
}

// OpenAICacheGuardCache 是缓存守卫需要的 Redis 能力（可选接口，由 repository 层的
// *tempUnschedCache 实现，通过类型断言接入，零 DI 改动）。
type OpenAICacheGuardCache interface {
	GetOpenAICacheGuardConfig(ctx context.Context) (string, error)
	RecordOpenAICacheGuardSessionRequest(
		ctx context.Context,
		accountID int64,
		modelKey, sessionID string,
		promptTokens, cacheReadTokens int64,
		maxRequests, ttlSeconds int,
	) (OpenAICacheGuardSessionSnapshot, error)
}

type openAICacheGuardSettings struct {
	Enabled         bool
	DryRun          bool
	GroupIDs        []int64
	SampleRequests  int
	MinCacheHitRate float64
	MinPromptTokens int
	SessionTTL      time.Duration

	// v2（账号级口径）配置，仅在 Mode == account_v2 时生效。
	Mode                   string
	AccountWindow          time.Duration
	AccountSessionCap      int
	AccountMinSamples      int
	AccountMinSessions     int
	AccountMinCacheHitRate float64
	AccountLowHitRate      float64
	AccountMinLowFraction  float64
	IdleGap                time.Duration
	ConfirmAfter           time.Duration
	TempUnschedDuration    time.Duration
	EvalInterval           time.Duration
	// AccountHardStopEnabled 控制 v2 的二次确认硬停（schedulable=false，人工恢复）。
	// 默认 true（保持既有行为）；false 时 v2 只做首次临时停调，并在停调后清空窗口，
	// 恢复后用新证据重新评估，不再硬停。
	AccountHardStopEnabled bool

	// burst（v3，2026-12-26）：会话级连续异常 → 账号临时停调循环。
	// 仅在 BurstEnabled 为 true 时生效，与 Mode 无关。
	BurstEnabled              bool
	BurstDryRun               bool
	BurstTurns                int
	BurstMinUncachedTokens    int
	BurstMaxHitRate           float64
	BurstTempUnsched          time.Duration
	BurstMinAvailableAccounts int
}

func defaultOpenAICacheGuardSettings() openAICacheGuardSettings {
	return openAICacheGuardSettings{
		Enabled:         false,
		DryRun:          true,
		GroupIDs:        []int64{openAICacheGuardDefaultGroupID},
		SampleRequests:  10,
		MinCacheHitRate: 0.80,
		MinPromptTokens: 1024,
		SessionTTL:      24 * time.Hour,

		Mode:                   openAICacheGuardModeSessionV1,
		AccountWindow:          7 * 24 * time.Hour,
		AccountSessionCap:      20,
		AccountMinSamples:      50,
		AccountMinSessions:     5,
		AccountMinCacheHitRate: 0.85,
		AccountLowHitRate:      0.80,
		AccountMinLowFraction:  0.20,
		IdleGap:                10 * time.Minute,
		ConfirmAfter:           6 * time.Hour,
		TempUnschedDuration:    30 * time.Minute,
		EvalInterval:           time.Minute,
		AccountHardStopEnabled: true,

		BurstEnabled:              false,
		BurstDryRun:               true,
		BurstTurns:                10,
		BurstMinUncachedTokens:    8000,
		BurstMaxHitRate:           0.80,
		BurstTempUnsched:          30 * time.Minute,
		BurstMinAvailableAccounts: 0,
	}
}

type openAICacheGuardRawSettings struct {
	Enabled           *bool    `json:"enabled"`
	DryRun            *bool    `json:"dry_run"`
	GroupIDs          *[]int64 `json:"group_ids"`
	SampleRequests    *int     `json:"sample_requests"`
	MinCacheHitRate   *float64 `json:"min_cache_hit_rate"`
	MinPromptTokens   *int     `json:"min_prompt_tokens"`
	SessionTTLSeconds *int     `json:"session_ttl_seconds"`

	Mode                   *string  `json:"mode"`
	AccountWindowSeconds   *int     `json:"account_window_seconds"`
	AccountSessionCap      *int     `json:"account_session_cap"`
	AccountMinSamples      *int     `json:"account_min_samples"`
	AccountMinSessions     *int     `json:"account_min_sessions"`
	AccountMinCacheHitRate *float64 `json:"account_min_cache_hit_rate"`
	AccountLowHitRate      *float64 `json:"account_low_hit_rate"`
	AccountMinLowFraction  *float64 `json:"account_min_low_fraction"`
	IdleGapSeconds         *int     `json:"idle_gap_seconds"`
	ConfirmSeconds         *int     `json:"confirm_seconds"`
	TempUnschedSeconds     *int     `json:"temp_unsched_seconds"`
	EvalIntervalSeconds    *int     `json:"eval_interval_seconds"`
	AccountHardStopEnabled *bool    `json:"account_hard_stop_enabled"`

	BurstEnabled              *bool    `json:"burst_enabled"`
	BurstDryRun               *bool    `json:"burst_dry_run"`
	BurstTurns                *int     `json:"burst_turns"`
	BurstMinUncachedTokens    *int     `json:"burst_min_uncached_tokens"`
	BurstMaxHitRate           *float64 `json:"burst_max_hit_rate"`
	BurstTempUnschedSeconds   *int     `json:"burst_temp_unsched_seconds"`
	BurstMinAvailableAccounts *int     `json:"burst_min_available_accounts"`
}

func parseOpenAICacheGuardSettings(raw string) (openAICacheGuardSettings, error) {
	cfg := defaultOpenAICacheGuardSettings()
	if strings.TrimSpace(raw) == "" {
		return cfg, nil
	}
	var parsed openAICacheGuardRawSettings
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		return cfg, err
	}
	if parsed.Enabled != nil {
		cfg.Enabled = *parsed.Enabled
	}
	if parsed.DryRun != nil {
		cfg.DryRun = *parsed.DryRun
	}
	if parsed.GroupIDs != nil {
		ids := make([]int64, 0, len(*parsed.GroupIDs))
		seen := make(map[int64]struct{}, len(*parsed.GroupIDs))
		for _, id := range *parsed.GroupIDs {
			if id <= 0 {
				continue
			}
			if _, ok := seen[id]; ok {
				continue
			}
			seen[id] = struct{}{}
			ids = append(ids, id)
		}
		if len(ids) > 0 {
			cfg.GroupIDs = ids
		}
	}
	cfg.SampleRequests = openAITextGuardIntOr(parsed.SampleRequests, cfg.SampleRequests, 3, 100)
	cfg.MinCacheHitRate = openAITextGuardFloatOr(parsed.MinCacheHitRate, cfg.MinCacheHitRate, 0, 1)
	cfg.MinPromptTokens = openAITextGuardIntOr(parsed.MinPromptTokens, cfg.MinPromptTokens, 0, 10_000_000)
	cfg.SessionTTL = time.Duration(openAITextGuardIntOr(parsed.SessionTTLSeconds, int(cfg.SessionTTL.Seconds()), 60, 7*24*3600)) * time.Second

	if parsed.Mode != nil {
		switch strings.TrimSpace(*parsed.Mode) {
		case openAICacheGuardModeAccountV2:
			cfg.Mode = openAICacheGuardModeAccountV2
		case openAICacheGuardModeSessionV1:
			cfg.Mode = openAICacheGuardModeSessionV1
		}
	}
	cfg.AccountWindow = time.Duration(openAITextGuardIntOr(parsed.AccountWindowSeconds, int(cfg.AccountWindow.Seconds()), 3600, 30*24*3600)) * time.Second
	cfg.AccountSessionCap = openAITextGuardIntOr(parsed.AccountSessionCap, cfg.AccountSessionCap, 1, 1000)
	cfg.AccountMinSamples = openAITextGuardIntOr(parsed.AccountMinSamples, cfg.AccountMinSamples, 10, 100_000)
	cfg.AccountMinSessions = openAITextGuardIntOr(parsed.AccountMinSessions, cfg.AccountMinSessions, 1, 1000)
	cfg.AccountMinCacheHitRate = openAITextGuardFloatOr(parsed.AccountMinCacheHitRate, cfg.AccountMinCacheHitRate, 0, 1)
	cfg.AccountLowHitRate = openAITextGuardFloatOr(parsed.AccountLowHitRate, cfg.AccountLowHitRate, 0, 1)
	cfg.AccountMinLowFraction = openAITextGuardFloatOr(parsed.AccountMinLowFraction, cfg.AccountMinLowFraction, 0, 1)
	cfg.IdleGap = time.Duration(openAITextGuardIntOr(parsed.IdleGapSeconds, int(cfg.IdleGap.Seconds()), 0, 24*3600)) * time.Second
	cfg.ConfirmAfter = time.Duration(openAITextGuardIntOr(parsed.ConfirmSeconds, int(cfg.ConfirmAfter.Seconds()), 0, 30*24*3600)) * time.Second
	cfg.TempUnschedDuration = time.Duration(openAITextGuardIntOr(parsed.TempUnschedSeconds, int(cfg.TempUnschedDuration.Seconds()), 60, 24*3600)) * time.Second
	cfg.EvalInterval = time.Duration(openAITextGuardIntOr(parsed.EvalIntervalSeconds, int(cfg.EvalInterval.Seconds()), 5, 3600)) * time.Second
	if parsed.AccountHardStopEnabled != nil {
		cfg.AccountHardStopEnabled = *parsed.AccountHardStopEnabled
	}

	if parsed.BurstEnabled != nil {
		cfg.BurstEnabled = *parsed.BurstEnabled
	}
	if parsed.BurstDryRun != nil {
		cfg.BurstDryRun = *parsed.BurstDryRun
	}
	cfg.BurstTurns = openAITextGuardIntOr(parsed.BurstTurns, cfg.BurstTurns, 3, 100)
	cfg.BurstMinUncachedTokens = openAITextGuardIntOr(parsed.BurstMinUncachedTokens, cfg.BurstMinUncachedTokens, 0, 10_000_000)
	cfg.BurstMaxHitRate = openAITextGuardFloatOr(parsed.BurstMaxHitRate, cfg.BurstMaxHitRate, 0, 1)
	cfg.BurstTempUnsched = time.Duration(openAITextGuardIntOr(parsed.BurstTempUnschedSeconds, int(cfg.BurstTempUnsched.Seconds()), 60, 24*3600)) * time.Second
	cfg.BurstMinAvailableAccounts = openAITextGuardIntOr(parsed.BurstMinAvailableAccounts, cfg.BurstMinAvailableAccounts, 0, 1000)
	return cfg, nil
}

func openAICacheGuardAccountInScope(groupIDs []int64, cfg openAICacheGuardSettings) bool {
	if len(cfg.GroupIDs) == 0 {
		return true
	}
	for _, wanted := range cfg.GroupIDs {
		for _, got := range groupIDs {
			if got == wanted {
				return true
			}
		}
	}
	return false
}

func openAICacheGuardHitRate(cacheReadTokens, promptTokens int64) float64 {
	if promptTokens <= 0 {
		return 0
	}
	return float64(cacheReadTokens) / float64(promptTokens)
}

// shouldStopOpenAICacheGuardSession 是触发判定的纯函数：仅当已经累计到目标请求数且
// 累计缓存命中率严格低于阈值时触发。命中率等于阈值不触发。
func shouldStopOpenAICacheGuardSession(snapshot OpenAICacheGuardSessionSnapshot, cfg openAICacheGuardSettings) (hitRate float64, stop bool) {
	if snapshot.Count != cfg.SampleRequests || snapshot.PromptTokens <= 0 {
		return 0, false
	}
	// 完全无缓存（前10次 cache_read 合计 0）视为正常，不能按低缓存停号；与 UA 无关。
	if snapshot.CacheReadTokens <= 0 {
		return 0, false
	}
	hitRate = openAICacheGuardHitRate(snapshot.CacheReadTokens, snapshot.PromptTokens)
	return hitRate, hitRate < cfg.MinCacheHitRate
}

// ---------------------------------------------------------------------------
// 运行时：配置缓存 / 队列 / worker
// ---------------------------------------------------------------------------

type openAICacheGuardEvent struct {
	accountID int64
	model     string
	sessionID string
	userAgent string
	groupIDs  []int64
	// promptTokens = input + cache_read + cache_creation（该请求的总输入）。
	promptTokens    int64
	cacheReadTokens int64
	// uncachedTokens 是未命中缓存的输入（billingUsageTokens().InputTokens），burst 规则的「长输入」判据。
	uncachedTokens int64
	rl             *RateLimitService
}

type openAICacheGuardCacheHolder struct {
	cache OpenAICacheGuardCache
}

type openAICacheGuardRuntime struct {
	once  sync.Once
	queue chan openAICacheGuardEvent

	cfgMu    sync.Mutex
	cfg      openAICacheGuardSettings
	cfgAt    time.Time
	cfgValid bool

	cache             atomic.Value // *openAICacheGuardCacheHolder
	dropped           atomic.Uint64
	lastCacheErrLogNs atomic.Int64
}

var openAICacheGuard = &openAICacheGuardRuntime{}

func (rt *openAICacheGuardRuntime) registeredCache() OpenAICacheGuardCache {
	holder, _ := rt.cache.Load().(*openAICacheGuardCacheHolder)
	if holder == nil {
		return nil
	}
	return holder.cache
}

func openAICacheGuardCacheFor(rl *RateLimitService) OpenAICacheGuardCache {
	if rl == nil {
		return nil
	}
	cache, ok := rl.tempUnschedCache.(OpenAICacheGuardCache)
	if !ok || cache == nil {
		return nil
	}
	rt := openAICacheGuard
	if rt.registeredCache() != cache {
		rt.cache.Store(&openAICacheGuardCacheHolder{cache: cache})
	}
	return cache
}

func (rt *openAICacheGuardRuntime) logCacheError(op string, err error) {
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
	slog.Warn("openai_cache_guard_cache_error", "op", op, "error", err)
}

// settings 读取配置（进程内 30s 缓存）。Redis 不可用时沿用上一次有效配置；
// 首次即失败则返回内置默认（关闭）。
func (rt *openAICacheGuardRuntime) settings(ctx context.Context) openAICacheGuardSettings {
	rt.cfgMu.Lock()
	defer rt.cfgMu.Unlock()
	now := time.Now()
	if rt.cfgValid && now.Sub(rt.cfgAt) < openAICacheGuardConfigTTL {
		return rt.cfg
	}
	cache := rt.registeredCache()
	if cache == nil {
		return defaultOpenAICacheGuardSettings()
	}
	fetchCtx, cancel := context.WithTimeout(ctx, openAICacheGuardConfigTimeout)
	raw, err := cache.GetOpenAICacheGuardConfig(fetchCtx)
	cancel()
	if err != nil {
		rt.logCacheError("get_config", err)
		if rt.cfgValid {
			return rt.cfg
		}
		return defaultOpenAICacheGuardSettings()
	}
	cfg, parseErr := parseOpenAICacheGuardSettings(raw)
	if parseErr != nil {
		slog.Warn("openai_cache_guard_config_invalid", "error", parseErr)
	}
	rt.cfg, rt.cfgAt, rt.cfgValid = cfg, now, true
	return cfg
}

func (rt *openAICacheGuardRuntime) enqueue(event openAICacheGuardEvent) {
	rt.once.Do(func() {
		rt.queue = make(chan openAICacheGuardEvent, openAICacheGuardQueueSize)
		go rt.run()
	})
	select {
	case rt.queue <- event:
	default:
		if dropped := rt.dropped.Add(1); dropped%100 == 1 {
			slog.Warn("openai_cache_guard_sample_dropped", "dropped", dropped)
		}
	}
}

func (rt *openAICacheGuardRuntime) run() {
	for event := range rt.queue {
		rt.process(event)
	}
}

func (rt *openAICacheGuardRuntime) process(event openAICacheGuardEvent) {
	if event.rl == nil || event.accountID <= 0 || strings.TrimSpace(event.model) == "" || strings.TrimSpace(event.sessionID) == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), openAICacheGuardRedisTimeout)
	defer cancel()

	cache := openAICacheGuardCacheFor(event.rl)
	if cache == nil {
		return
	}
	cfg := rt.settings(ctx)
	if !cfg.Enabled {
		return
	}
	if !openAICacheGuardAccountInScope(event.groupIDs, cfg) {
		return
	}
	if !isOpenAITextModelForRateLimitGuard(event.model, defaultOpenAITextRateLimitGuardSettings()) {
		return
	}
	if event.promptTokens < int64(cfg.MinPromptTokens) {
		return
	}

	if cfg.Mode == openAICacheGuardModeAccountV2 {
		// v2：会话级判定只观测告警，停号只走账号级口径。
		rt.observeOpenAICacheGuardSession(ctx, event, cfg, cache)
		rt.processOpenAICacheGuardAccount(event, cfg)
	} else {
		rt.processOpenAICacheGuardSessionStop(ctx, event, cfg, cache)
	}

	// burst（v3）：会话级连续异常 → 账号临时停调循环；与 Mode 无关，未启用时直接返回。
	rt.processOpenAICacheGuardBurst(event, cfg)
}

// processOpenAICacheGuardSessionStop 是 v1 口径：会话前 N 次累计低于阈值即停号。
func (rt *openAICacheGuardRuntime) processOpenAICacheGuardSessionStop(
	ctx context.Context,
	event openAICacheGuardEvent,
	cfg openAICacheGuardSettings,
	cache OpenAICacheGuardCache,
) {
	snapshot, err := cache.RecordOpenAICacheGuardSessionRequest(
		ctx,
		event.accountID,
		event.model,
		event.sessionID,
		event.promptTokens,
		event.cacheReadTokens,
		cfg.SampleRequests,
		int(cfg.SessionTTL.Seconds()),
	)
	if err != nil {
		rt.logCacheError("record_session", err)
		return
	}
	hitRate, stop := shouldStopOpenAICacheGuardSession(snapshot, cfg)
	if !stop {
		return
	}

	attrs := []any{
		"account_id", event.accountID,
		"model", event.model,
		"session_id_hash", openAICacheGuardSessionIDHash(event.sessionID),
		"requests", snapshot.Count,
		"prompt_tokens", snapshot.PromptTokens,
		"cache_read_tokens", snapshot.CacheReadTokens,
		"cache_hit_rate", hitRate,
		"min_cache_hit_rate", cfg.MinCacheHitRate,
		"dry_run", cfg.DryRun,
	}
	if cfg.DryRun {
		slog.Info("openai_cache_guard_would_stop", attrs...)
		return
	}
	slog.Warn("openai_cache_guard_stop_triggered", attrs...)

	if event.rl.accountRepo == nil {
		slog.Warn("openai_cache_guard_write_failed", "account_id", event.accountID, "reason", "account_repo_unavailable")
		return
	}
	dbCtx, dbCancel := context.WithTimeout(context.Background(), openAICacheGuardDBTimeout)
	defer dbCancel()
	if err := event.rl.accountRepo.SetSchedulable(dbCtx, event.accountID, false); err != nil {
		slog.Warn("openai_cache_guard_write_failed", "account_id", event.accountID, "error", err)
		return
	}
	slog.Warn("openai_cache_guard_account_stopped", attrs...)
}

// observeOpenAICacheGuardSession 在 v2 模式下继续累计会话级样本，但只输出告警，不写库。
func (rt *openAICacheGuardRuntime) observeOpenAICacheGuardSession(
	ctx context.Context,
	event openAICacheGuardEvent,
	cfg openAICacheGuardSettings,
	cache OpenAICacheGuardCache,
) {
	snapshot, err := cache.RecordOpenAICacheGuardSessionRequest(
		ctx,
		event.accountID,
		event.model,
		event.sessionID,
		event.promptTokens,
		event.cacheReadTokens,
		cfg.SampleRequests,
		int(cfg.SessionTTL.Seconds()),
	)
	if err != nil {
		rt.logCacheError("record_session", err)
		return
	}
	hitRate, stop := shouldStopOpenAICacheGuardSession(snapshot, cfg)
	if !stop {
		return
	}
	slog.Warn("openai_cache_guard_session_low_cache",
		"account_id", event.accountID,
		"model", event.model,
		"session_id_hash", openAICacheGuardSessionIDHash(event.sessionID),
		"requests", snapshot.Count,
		"prompt_tokens", snapshot.PromptTokens,
		"cache_read_tokens", snapshot.CacheReadTokens,
		"cache_hit_rate", hitRate,
		"min_cache_hit_rate", cfg.MinCacheHitRate,
		"action", "observe_only")
}

// openAICacheGuardSessionIDHash 只用于日志关联，避免输出完整客户端 session_id。
// 用 SHA-256 前 16 个 hex 字符，与 repository 层 Redis key 里的 session token 长度一致。
func openAICacheGuardSessionIDHash(sessionID string) string {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(sessionID))
	return hex.EncodeToString(sum[:8])
}

// observeOpenAICacheGuardUsage 在 RecordUsage 里采样一次成功请求（仅入队，不访问 Redis）。
func (s *OpenAIGatewayService) observeOpenAICacheGuardUsage(input *OpenAIRecordUsageInput) {
	if s == nil || s.rateLimitService == nil || input == nil || input.Account == nil || input.Result == nil {
		return
	}
	account := input.Account
	if !account.IsOpenAI() || account.IsShadow() {
		return
	}
	if account.IsPoolMode() && !account.IsCustomErrorCodesEnabled() {
		return
	}
	sessionID := strings.TrimSpace(input.SessionID)
	if sessionID == "" {
		return
	}
	model := strings.TrimSpace(input.Result.Model)
	if model == "" {
		return
	}
	if !isOpenAITextModelForRateLimitGuard(model, defaultOpenAITextRateLimitGuardSettings()) {
		return
	}
	tokens := input.Result.Usage.billingUsageTokens()
	promptTokens := int64(tokens.InputTokens + tokens.CacheReadTokens + tokens.CacheCreationTokens)
	if promptTokens <= 0 {
		return
	}
	groupIDs := append([]int64(nil), account.GroupIDs...)
	openAICacheGuard.enqueue(openAICacheGuardEvent{
		accountID:       account.ID,
		model:           model,
		sessionID:       sessionID,
		userAgent:       input.UserAgent,
		groupIDs:        groupIDs,
		promptTokens:    promptTokens,
		cacheReadTokens: int64(tokens.CacheReadTokens),
		uncachedTokens:  int64(tokens.InputTokens),
		rl:              s.rateLimitService,
	})
}
