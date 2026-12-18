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
//   - AsyncOpenAI/Python 这类客户端的 0 缓存请求视为正常：命中前缀时仅忽略
//     cache_read_tokens == 0 的请求；如果存在缓存但命中率仍然很低，请求照常计入。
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
	openAICacheGuardDBTimeout     = 3 * time.Second

	openAICacheGuardDefaultGroupID = 5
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
	Enabled                          bool
	DryRun                           bool
	GroupIDs                         []int64
	SampleRequests                   int
	MinCacheHitRate                  float64
	MinPromptTokens                  int
	IgnoreZeroCacheUserAgentPrefixes []string
	SessionTTL                       time.Duration
}

func defaultOpenAICacheGuardSettings() openAICacheGuardSettings {
	return openAICacheGuardSettings{
		Enabled:                          false,
		DryRun:                           true,
		GroupIDs:                         []int64{openAICacheGuardDefaultGroupID},
		SampleRequests:                   10,
		MinCacheHitRate:                  0.80,
		MinPromptTokens:                  1024,
		IgnoreZeroCacheUserAgentPrefixes: []string{"AsyncOpenAI/Python"},
		SessionTTL:                       24 * time.Hour,
	}
}

type openAICacheGuardRawSettings struct {
	Enabled                          *bool     `json:"enabled"`
	DryRun                           *bool     `json:"dry_run"`
	GroupIDs                         *[]int64  `json:"group_ids"`
	SampleRequests                   *int      `json:"sample_requests"`
	MinCacheHitRate                  *float64  `json:"min_cache_hit_rate"`
	MinPromptTokens                  *int      `json:"min_prompt_tokens"`
	IgnoreZeroCacheUserAgentPrefixes *[]string `json:"ignore_zero_cache_user_agent_prefixes"`
	SessionTTLSeconds                *int      `json:"session_ttl_seconds"`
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
	if parsed.IgnoreZeroCacheUserAgentPrefixes != nil {
		prefixes := make([]string, 0, len(*parsed.IgnoreZeroCacheUserAgentPrefixes))
		seen := make(map[string]struct{}, len(*parsed.IgnoreZeroCacheUserAgentPrefixes))
		for _, prefix := range *parsed.IgnoreZeroCacheUserAgentPrefixes {
			prefix = strings.TrimSpace(prefix)
			if prefix == "" {
				continue
			}
			key := strings.ToLower(prefix)
			if _, ok := seen[key]; ok {
				continue
			}
			seen[key] = struct{}{}
			prefixes = append(prefixes, prefix)
		}
		cfg.IgnoreZeroCacheUserAgentPrefixes = prefixes
	}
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

func openAICacheGuardZeroCacheIgnored(userAgent string, cfg openAICacheGuardSettings) bool {
	userAgent = strings.TrimSpace(userAgent)
	if userAgent == "" {
		return false
	}
	lower := strings.ToLower(userAgent)
	for _, prefix := range cfg.IgnoreZeroCacheUserAgentPrefixes {
		if strings.HasPrefix(lower, strings.ToLower(strings.TrimSpace(prefix))) {
			return true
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
	hitRate = openAICacheGuardHitRate(snapshot.CacheReadTokens, snapshot.PromptTokens)
	return hitRate, hitRate < cfg.MinCacheHitRate
}

// ---------------------------------------------------------------------------
// 运行时：配置缓存 / 队列 / worker
// ---------------------------------------------------------------------------

type openAICacheGuardEvent struct {
	accountID       int64
	model           string
	sessionID       string
	userAgent       string
	groupIDs        []int64
	promptTokens    int64
	cacheReadTokens int64
	rl              *RateLimitService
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
	if event.cacheReadTokens == 0 && openAICacheGuardZeroCacheIgnored(event.userAgent, cfg) {
		return
	}
	if event.promptTokens < int64(cfg.MinPromptTokens) {
		return
	}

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
		rl:              s.rateLimitService,
	})
}
