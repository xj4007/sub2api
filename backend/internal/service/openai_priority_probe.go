package service

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai_compat"
	"github.com/tidwall/gjson"
)

// 主动探测（2026-12-19）：
// 当某个普通 session 粘性已超过 30 分钟上限、且其当前账号处于更低优先级档时，
// 不是直接迁移，而是先对最高档候选账号 × 当前模型发一个极小的真实 Responses
// 流式请求，测量首个语义 token 的到达时间（与服务 TTFT 同口径）。
//
// 探测规则：
//   - 仅 OpenAI APIKey 且走 Responses 的账号可探测；其他账号/模式保守视为“无健康证明”，
//     因此不会触发粘性迁移（仍保留旧粘性，不影响新会话的严格优先级）。
//   - 连续 SuccessCount 次成功且每次 TTFT <= 配置阈值才写 healthy；任一次失败/超时/
//     429/慢 TTFT 会清零连续计数并写入 failed。
//   - healthy 仅 ValidSeconds 内有效；过期后下一次等待迁移的请求会重新触发探测。
//   - 多实例通过 Redis SETNX 锁去重；本机还有内存节流，避免每个请求都打 Redis 锁。
//   - 探测不写用户 usage/账单，也不写守卫样本；仅少量真实上游 token 消耗。
//   - 不修改 PostgreSQL；健康状态只放 Redis。

const (
	openAIPriorityProbeStatusWarming = "warming"
	openAIPriorityProbeStatusHealthy = "healthy"
	openAIPriorityProbeStatusFailed  = "failed"

	openAIPriorityProbeTimeout             = 15 * time.Second
	openAIPriorityProbeMaxOutputTokens     = 64
	openAIPriorityProbeMaxBodyBytes        = 256 * 1024
	openAIPriorityProbeHealthKeyPrefix     = "openai_priority_scheduler:probe:"
	openAIPriorityProbeLockKeyPrefix       = "openai_priority_scheduler:probe_lock:"
	openAIPriorityProbeMinHealthTTLSeconds = 1800
)

type openAIPriorityProbeHealth struct {
	Status            string `json:"status"`
	Successes         int    `json:"successes"`
	StreakStartedAtMs int64  `json:"streak_started_at_ms"`
	LastProbeAtMs     int64  `json:"last_probe_at_ms"`
	LastSuccessAtMs   int64  `json:"last_success_at_ms"`
	TTFTMs            int    `json:"ttft_ms"`
	ExpiresAtMs       int64  `json:"expires_at_ms"`
	LastError         string `json:"last_error,omitempty"`
}

func openAIPriorityProbeKey(accountID int64, modelToken string) string {
	return fmt.Sprintf("%s%d:%s", openAIPriorityProbeHealthKeyPrefix, accountID, modelToken)
}

func openAIPriorityProbeLockKey(accountID int64, modelToken string) string {
	return fmt.Sprintf("%s%d:%s", openAIPriorityProbeLockKeyPrefix, accountID, modelToken)
}

func parseOpenAIPriorityProbeHealth(raw string) (openAIPriorityProbeHealth, bool) {
	health := openAIPriorityProbeHealth{}
	if strings.TrimSpace(raw) == "" {
		return health, false
	}
	if err := json.Unmarshal([]byte(raw), &health); err != nil {
		return openAIPriorityProbeHealth{}, false
	}
	return health, true
}

func openAIPriorityProbeFreshHealthy(health openAIPriorityProbeHealth, cfg openAIPriorityProbeConfig, nowMs int64) bool {
	if health.Status != openAIPriorityProbeStatusHealthy {
		return false
	}
	if health.ExpiresAtMs <= nowMs || health.Successes < cfg.SuccessCount {
		return false
	}
	if health.TTFTMs <= 0 || health.TTFTMs > cfg.TTFTMs {
		return false
	}
	return true
}

func openAIPriorityContext(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return ctx
}

// openAIPriorityProbeGuardBlocked 检查守卫是否在该健康证据之后触发过或仍在冷却。
// 守卫的 state 键按 canonical 上游模型存储；不依赖 peer 相对比较。
func (s *OpenAIGatewayService) openAIPriorityProbeGuardBlocked(
	ctx context.Context,
	account *Account,
	requestedModel string,
	streakStartedAtMs int64,
	nowMs int64,
) bool {
	if s == nil || s.rateLimitService == nil || account == nil {
		return false
	}
	cache := openAITextGuardCacheFor(s.rateLimitService)
	if cache == nil {
		return false
	}
	modelKey := openAITextGuardEventModel(account, requestedModel)
	if strings.TrimSpace(modelKey) == "" {
		return false
	}
	readCtx, cancel := context.WithTimeout(context.WithoutCancel(openAIPriorityContext(ctx)), openAIPrioritySchedulerRedisTimeout)
	defer cancel()
	state, ok, err := cache.GetOpenAITextGuardState(readCtx, account.ID, modelKey)
	if err != nil || !ok {
		return false
	}
	if state.CooldownUntilMs > nowMs {
		return true
	}
	if streakStartedAtMs > 0 && state.LastTripMs > streakStartedAtMs {
		return true
	}
	return false
}

func (s *OpenAIGatewayService) loadOpenAIPriorityProbeHealth(
	ctx context.Context,
	cfg openAIPrioritySchedulerConfig,
	account *Account,
	requestedModel string,
	nowMs int64,
) (openAIPriorityProbeHealth, bool) {
	if s == nil || account == nil || account.ID <= 0 || strings.TrimSpace(requestedModel) == "" {
		return openAIPriorityProbeHealth{}, false
	}
	if !account.IsOpenAI() || account.Type != AccountTypeAPIKey || !openai_compat.ShouldUseResponsesAPI(account.Extra) {
		return openAIPriorityProbeHealth{}, false
	}
	cache := s.openAIPriorityStateCache()
	if cache == nil {
		return openAIPriorityProbeHealth{}, false
	}
	key := openAIPriorityProbeKey(account.ID, openAIPriorityModelToken(requestedModel))
	readCtx, cancel := context.WithTimeout(context.WithoutCancel(openAIPriorityContext(ctx)), openAIPrioritySchedulerRedisTimeout)
	defer cancel()
	raw, err := cache.GetOpenAIPrioritySchedulerKV(readCtx, key)
	if err != nil || strings.TrimSpace(raw) == "" {
		return openAIPriorityProbeHealth{}, false
	}
	health, ok := parseOpenAIPriorityProbeHealth(raw)
	if !ok {
		return openAIPriorityProbeHealth{}, false
	}
	if s.openAIPriorityProbeGuardBlocked(ctx, account, requestedModel, health.StreakStartedAtMs, nowMs) {
		return health, false
	}
	if !openAIPriorityProbeFreshHealthy(health, cfg.Probe, nowMs) {
		return health, false
	}
	return health, true
}

func (s *OpenAIGatewayService) openAIPriorityHealthyTopAccounts(
	ctx context.Context,
	cfg openAIPrioritySchedulerConfig,
	req OpenAIAccountScheduleRequest,
	top []*Account,
	nowMs int64,
) ([]*Account, bool) {
	healthy := make([]*Account, 0, len(top))
	anyHealthy := false
	for _, account := range top {
		if account == nil {
			continue
		}
		health, ok := s.loadOpenAIPriorityProbeHealth(ctx, cfg, account, req.RequestedModel, nowMs)
		if ok {
			healthy = append(healthy, account)
			anyHealthy = true
			continue
		}
		s.maybeScheduleOpenAIPriorityProbe(ctx, cfg, account, req.RequestedModel, health, nowMs)
	}
	if !anyHealthy {
		return nil, false
	}
	return healthy, true
}

func (s *OpenAIGatewayService) reserveOpenAIPriorityProbeSlot(key string, nowMs, intervalMs int64) bool {
	if s == nil || key == "" {
		return false
	}
	if intervalMs < 1000 {
		intervalMs = 1000
	}
	s.openaiPriorityProbeThrottleMu.Lock()
	defer s.openaiPriorityProbeThrottleMu.Unlock()
	if s.openaiPriorityProbeThrottle == nil {
		s.openaiPriorityProbeThrottle = make(map[string]int64)
	}
	if next := s.openaiPriorityProbeThrottle[key]; next > nowMs {
		return false
	}
	s.openaiPriorityProbeThrottle[key] = nowMs + intervalMs
	if len(s.openaiPriorityProbeThrottle) > 4096 {
		for k, next := range s.openaiPriorityProbeThrottle {
			if next <= nowMs {
				delete(s.openaiPriorityProbeThrottle, k)
			}
		}
	}
	return true
}

func (s *OpenAIGatewayService) maybeScheduleOpenAIPriorityProbe(
	ctx context.Context,
	cfg openAIPrioritySchedulerConfig,
	account *Account,
	requestedModel string,
	health openAIPriorityProbeHealth,
	nowMs int64,
) {
	if s == nil || account == nil || account.ID <= 0 || !cfg.Probe.Enabled || strings.TrimSpace(requestedModel) == "" {
		return
	}
	if s.accountRepo == nil || s.httpUpstream == nil || !account.IsOpenAI() || account.Type != AccountTypeAPIKey {
		return
	}
	if !openai_compat.ShouldUseResponsesAPI(account.Extra) {
		return
	}
	intervalMs := int64(cfg.Probe.IntervalSeconds) * 1000
	if health.LastProbeAtMs > 0 && nowMs < health.LastProbeAtMs+intervalMs {
		return
	}
	stateCache := s.openAIPriorityStateCache()
	if stateCache == nil {
		return
	}
	modelToken := openAIPriorityModelToken(requestedModel)
	throttleKey := fmt.Sprintf("%d:%s", account.ID, modelToken)
	if !s.reserveOpenAIPriorityProbeSlot(throttleKey, nowMs, intervalMs) {
		return
	}
	lockTTL := cfg.Probe.IntervalSeconds
	if minLockTTL := int(openAIPriorityProbeTimeout/time.Second) + 5; lockTTL < minLockTTL {
		lockTTL = minLockTTL
	}
	accountID := account.ID
	// 锁获取放到后台，避免请求路径为一次探测等待 Redis 往返。
	go func() {
		lockCtx, cancel := context.WithTimeout(context.Background(), openAIPrioritySchedulerRedisTimeout)
		defer cancel()
		locked, err := stateCache.TryLockOpenAIPrioritySchedulerKey(lockCtx, openAIPriorityProbeLockKey(accountID, modelToken), lockTTL)
		if err != nil || !locked {
			return
		}
		s.runOpenAIPriorityProbe(accountID, requestedModel)
	}()
}

func (s *OpenAIGatewayService) runOpenAIPriorityProbe(accountID int64, requestedModel string) {
	if s == nil || accountID <= 0 || strings.TrimSpace(requestedModel) == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), openAIPriorityProbeTimeout+5*time.Second)
	defer cancel()
	cfg := s.openAIPrioritySchedulerConfig(ctx)
	if !cfg.Probe.Enabled {
		return
	}
	if s.accountRepo == nil || s.httpUpstream == nil {
		return
	}
	account, err := s.accountRepo.GetByID(ctx, accountID)
	if err != nil || account == nil {
		return
	}
	if !account.IsOpenAI() || account.Type != AccountTypeAPIKey {
		return
	}
	if !account.IsSchedulableForModelWithContext(ctx, requestedModel) {
		return
	}
	if !openai_compat.ShouldUseResponsesAPI(account.Extra) {
		return
	}
	nowMs := time.Now().UnixMilli()
	if s.openAIPriorityProbeGuardBlocked(ctx, account, requestedModel, 0, nowMs) {
		return
	}

	ttftMs, probeErr := s.executeOpenAIPriorityProbe(ctx, account, requestedModel)
	nowMs = time.Now().UnixMilli()
	// 探测期间配置可能变化；重新读取一次，禁用则丢弃本次结果。
	cfg = s.openAIPrioritySchedulerConfig(ctx)
	if !cfg.Probe.Enabled {
		return
	}
	if s.openAIPriorityProbeGuardBlocked(ctx, account, requestedModel, 0, nowMs) {
		return
	}

	stateCache := s.openAIPriorityStateCache()
	if stateCache == nil {
		return
	}
	modelToken := openAIPriorityModelToken(requestedModel)
	modelKey := openAIPriorityProbeKey(account.ID, modelToken)
	prevRaw, _ := stateCache.GetOpenAIPrioritySchedulerKV(ctx, modelKey)
	prev, hasPrev := parseOpenAIPriorityProbeHealth(prevRaw)

	health := openAIPriorityProbeHealth{LastProbeAtMs: nowMs}
	if probeErr != nil {
		health.Status = openAIPriorityProbeStatusFailed
		health.LastError = probeErr.Error()
		slog.Warn("openai_priority_probe_failed",
			"account_id", account.ID,
			"model", requestedModel,
			"error", probeErr,
		)
	} else {
		if ttftMs > cfg.Probe.TTFTMs {
			probeErr = fmt.Errorf("probe_ttft_slow: %dms > %dms", ttftMs, cfg.Probe.TTFTMs)
			health.Status = openAIPriorityProbeStatusFailed
			health.LastError = probeErr.Error()
			slog.Warn("openai_priority_probe_failed",
				"account_id", account.ID,
				"model", requestedModel,
				"ttft_ms", ttftMs,
				"error", probeErr,
			)
		} else {
			successes := 1
			streakStartedAtMs := nowMs
			if hasPrev && prev.Status == openAIPriorityProbeStatusWarming && prev.Successes > 0 && prev.StreakStartedAtMs > 0 &&
				!s.openAIPriorityProbeGuardBlocked(ctx, account, requestedModel, prev.StreakStartedAtMs, nowMs) {
				successes = prev.Successes + 1
				streakStartedAtMs = prev.StreakStartedAtMs
			}
			health.Status = openAIPriorityProbeStatusWarming
			health.Successes = successes
			health.StreakStartedAtMs = streakStartedAtMs
			health.LastSuccessAtMs = nowMs
			health.TTFTMs = ttftMs
			if successes >= cfg.Probe.SuccessCount {
				health.Status = openAIPriorityProbeStatusHealthy
				health.ExpiresAtMs = nowMs + int64(cfg.Probe.ValidSeconds)*1000
			}
			slog.Info("openai_priority_probe_success",
				"account_id", account.ID,
				"model", requestedModel,
				"ttft_ms", ttftMs,
				"successes", successes,
				"required", cfg.Probe.SuccessCount,
				"status", health.Status,
			)
		}
	}

	raw, marshalErr := json.Marshal(health)
	if marshalErr != nil {
		return
	}
	healthTTL := cfg.Probe.ValidSeconds * 2
	if healthTTL < openAIPriorityProbeMinHealthTTLSeconds {
		healthTTL = openAIPriorityProbeMinHealthTTLSeconds
	}
	writeCtx, writeCancel := context.WithTimeout(context.WithoutCancel(ctx), openAIPrioritySchedulerRedisTimeout)
	defer writeCancel()
	if err := stateCache.SetOpenAIPrioritySchedulerKV(writeCtx, modelKey, string(raw), healthTTL); err != nil {
		slog.Warn("openai_priority_probe_health_write_failed",
			"account_id", account.ID,
			"model", requestedModel,
			"error", err,
		)
	}
}

func openAIPriorityProbePayload(model string) []byte {
	body, _ := json.Marshal(map[string]any{
		"model": model,
		"input": []map[string]any{
			{
				"role": "user",
				"content": []map[string]any{
					{"type": "input_text", "text": "Reply with OK."},
				},
			},
		},
		"instructions":      openai.DefaultInstructions,
		"max_output_tokens": openAIPriorityProbeMaxOutputTokens,
		"stream":            true,
	})
	return body
}

// executeOpenAIPriorityProbe 发一个极小的真实 Responses 流式请求并返回首个语义
// token 的到达时间。仅 APIKey + Responses 账号可执行。
func (s *OpenAIGatewayService) executeOpenAIPriorityProbe(
	ctx context.Context,
	account *Account,
	requestedModel string,
) (int, error) {
	if s == nil || s.httpUpstream == nil || account == nil {
		return 0, errors.New("probe_unavailable")
	}
	if !account.IsOpenAI() || account.Type != AccountTypeAPIKey || !openai_compat.ShouldUseResponsesAPI(account.Extra) {
		return 0, errors.New("probe_unsupported_account")
	}
	apiKey := strings.TrimSpace(account.GetOpenAIApiKey())
	if apiKey == "" {
		return 0, errors.New("probe_missing_api_key")
	}
	baseURL := strings.TrimSpace(account.GetOpenAIBaseURL())
	if baseURL == "" {
		baseURL = "https://api.openai.com"
	}
	normalizedBaseURL, err := s.validateUpstreamBaseURL(baseURL)
	if err != nil {
		return 0, fmt.Errorf("probe_invalid_base_url: %w", err)
	}
	upstreamModel := strings.TrimSpace(account.GetMappedModel(requestedModel))
	if upstreamModel == "" {
		upstreamModel = strings.TrimSpace(requestedModel)
	}
	if upstreamModel == "" {
		return 0, errors.New("probe_missing_model")
	}
	probeURL := buildOpenAIResponsesURLForPlatform(account.Platform, normalizedBaseURL)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, probeURL, bytes.NewReader(openAIPriorityProbePayload(upstreamModel)))
	if err != nil {
		return 0, fmt.Errorf("probe_build_request: %w", err)
	}
	req = req.WithContext(WithHTTPUpstreamProfile(req.Context(), HTTPUpstreamProfileOpenAI))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Authorization", "Bearer "+apiKey)
	applyOpenAICodexProbeHeaders(req.Header)
	account.ApplyHeaderOverrides(req.Context(), req.Header)

	proxyURL := ""
	if account.ProxyID != nil && account.Proxy != nil {
		proxyURL = account.Proxy.URL()
	}
	start := time.Now()
	resp, err := s.httpUpstream.Do(req, proxyURL, account.ID, account.Concurrency)
	if err != nil {
		return 0, fmt.Errorf("probe_request: %w", err)
	}
	if resp == nil {
		return 0, errors.New("probe_empty_response")
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return 0, fmt.Errorf("probe_http_status: %d", resp.StatusCode)
	}
	return readOpenAIPriorityProbeTTFT(resp, start, s.openAITTFTMode(ctx))
}

func readOpenAIPriorityProbeTTFT(resp *http.Response, start time.Time, ttftMode string) (int, error) {
	if resp == nil || resp.Body == nil {
		return 0, errors.New("probe_missing_response_body")
	}
	contentType := strings.ToLower(resp.Header.Get("Content-Type"))
	if strings.Contains(contentType, "application/json") && !strings.Contains(contentType, "text/event-stream") {
		data, err := io.ReadAll(io.LimitReader(resp.Body, openAIPriorityProbeMaxBodyBytes))
		if err != nil {
			return 0, fmt.Errorf("probe_read_body: %w", err)
		}
		if len(bytes.TrimSpace(data)) == 0 {
			return 0, errors.New("probe_empty_body")
		}
		if gjson.GetBytes(data, "error").Exists() ||
			strings.EqualFold(strings.TrimSpace(gjson.GetBytes(data, "status").String()), "failed") {
			return 0, errors.New("probe_upstream_failed")
		}
		ms := int(time.Since(start).Milliseconds())
		if ms < 1 {
			ms = 1
		}
		return ms, nil
	}
	reader := bufio.NewReaderSize(io.LimitReader(resp.Body, openAIPriorityProbeMaxBodyBytes), 32*1024)
	eventType := ""
	var dataLines []string
	for {
		line, readErr := reader.ReadString('\n')
		if len(line) > 0 {
			trimmed := strings.TrimRight(line, "\r\n")
			switch {
			case trimmed == "":
				eventType = ""
				dataLines = dataLines[:0]
			case strings.HasPrefix(trimmed, "event:"):
				eventType = strings.TrimSpace(trimmed[len("event:"):])
				dataLines = dataLines[:0]
			case strings.HasPrefix(trimmed, "data:"):
				data := strings.TrimSpace(trimmed[len("data:"):])
				if data == "" {
					break
				}
				if data == "[DONE]" {
					return 0, errors.New("probe_stream_done_without_token")
				}
				dataLines = append(dataLines, data)
				joined := strings.Join(dataLines, "\n")
				if !gjson.Valid(joined) {
					break
				}
				dataEventType := eventType
				if dataEventType == "" {
					dataEventType = strings.TrimSpace(gjson.Get(joined, "type").String())
				}
				if dataEventType == "response.failed" || dataEventType == "error" {
					return 0, errors.New("probe_upstream_failed_event")
				}
				if openAIStreamDataStartsTTFT(joined, eventType, false, ttftMode) {
					ms := int(time.Since(start).Milliseconds())
					if ms < 1 {
						ms = 1
					}
					return ms, nil
				}
				// 完整 JSON 事件已判定为非首 token（如 response.created）；
				// 清空缓冲，兼容不发送空行的上游事件流。
				dataLines = dataLines[:0]
			}
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				return 0, errors.New("probe_stream_ended_without_token")
			}
			return 0, fmt.Errorf("probe_stream_read: %w", readErr)
		}
	}
}
