package service

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

// Smart TTFT is a reversible scheduling preference, never an account mutation.
// Keep the config, passive evidence and probes separate from v4 and from billing.
type smartTTFTCache interface {
	GetSmartTTFTConfig(context.Context) (string, error)
	ReadSmartTTFT(context.Context, []string) (map[string]string, error)
	UpdateSmartTTFT(context.Context, []string, func(map[string]string) (map[string]string, error), time.Duration) error
}

const smartTTFTPrefix = "smart_ttft_guard:v1:"

type smartTTFTConfig struct {
	Enabled         bool    `json:"enabled"`
	DryRun          bool    `json:"dry_run"`
	Groups          []int64 `json:"groups"`
	Channel         bool    `json:"channel_enabled"`
	StrictDS        bool    `json:"deepseek_strict_priority"`
	Probe           bool    `json:"probe_enabled"`
	ProbeDailyLimit int     `json:"probe_daily_limit"`
	Epoch           int     `json:"epoch"`
}

func parseSmartTTFTConfig(raw string) (smartTTFTConfig, error) {
	cfg := smartTTFTConfig{DryRun: true, ProbeDailyLimit: 100}
	if strings.TrimSpace(raw) == "" {
		return cfg, nil
	}
	d := json.NewDecoder(strings.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(&cfg); err != nil {
		return smartTTFTConfig{}, err
	}
	if d.Decode(new(any)) != io.EOF || cfg.Epoch < 0 || cfg.ProbeDailyLimit < 1 || cfg.ProbeDailyLimit > 10000 || (cfg.Enabled && len(cfg.Groups) == 0) || slices.ContainsFunc(cfg.Groups, func(id int64) bool { return id <= 0 }) {
		return smartTTFTConfig{}, fmt.Errorf("invalid smart TTFT settings")
	}
	return cfg, nil
}

type smartTTFTSettings struct {
	cfg   smartTTFTConfig
	until time.Time
}
type smartTTFTRuntime struct {
	config      atomic.Pointer[smartTTFTSettings]
	refresh     sync.Mutex
	writes      atomic.Int32
	probes      atomic.Int32
	lastWarning atomic.Int64
	probeMu     sync.Mutex
	probeNext   map[string]int64
}

func (s *OpenAIGatewayService) smartCache() smartTTFTCache {
	if s == nil || s.rateLimitService == nil {
		return nil
	}
	cache, _ := s.rateLimitService.tempUnschedCache.(smartTTFTCache)
	return cache
}
func (rt *smartTTFTRuntime) warn(op string) {
	now := time.Now().Unix()
	prev := rt.lastWarning.Load()
	if now-prev >= 30 && rt.lastWarning.CompareAndSwap(prev, now) {
		slog.Warn("smart_ttft_degraded", "operation", op)
	}
}
func (s *OpenAIGatewayService) smartConfig(ctx context.Context) smartTTFTConfig {
	if ctx == nil {
		ctx = context.Background()
	}
	cache := s.smartCache()
	if cache == nil {
		return smartTTFTConfig{}
	}
	rt := &s.smartTTFT
	now := time.Now()
	prev := rt.config.Load()
	if prev != nil && now.Before(prev.until) {
		return prev.cfg
	}
	if !rt.refresh.TryLock() {
		if prev != nil {
			return prev.cfg
		}
		return smartTTFTConfig{}
	}
	defer rt.refresh.Unlock()
	if next := rt.config.Load(); next != nil && now.Before(next.until) {
		return next.cfg
	}
	c, cancel := context.WithTimeout(context.WithoutCancel(ctx), 150*time.Millisecond)
	defer cancel()
	raw, err := cache.GetSmartTTFTConfig(c)
	cfg := smartTTFTConfig{}
	ttl := 30 * time.Second
	if err != nil {
		rt.warn("config_read")
		ttl = 5 * time.Second
		// A temporary config read failure must not re-enable global v4 trips mid-rollout.
		if prev != nil {
			cfg = prev.cfg
		}
	} else if parsed, err := parseSmartTTFTConfig(raw); err != nil {
		rt.warn("config_invalid")
	} else {
		cfg = parsed
	}
	rt.config.Store(&smartTTFTSettings{cfg: cfg, until: now.Add(ttl)})
	return cfg
}
func (s *OpenAIGatewayService) smartForGroup(ctx context.Context, group *int64) (smartTTFTConfig, bool) {
	if ctx == nil {
		ctx = context.Background()
	}
	if group == nil || *group <= 0 {
		return smartTTFTConfig{}, false
	}
	cfg := s.smartConfig(ctx)
	return cfg, cfg.Enabled && slices.Contains(cfg.Groups, *group) && s.isOpenAIAdvancedSchedulerStickyWeightedEnabled(ctx)
}
func (s *OpenAIGatewayService) smartReplacesLegacy(ctx context.Context, group *int64) bool {
	cfg, ok := s.smartForGroup(ctx, group)
	return ok && !cfg.DryRun
}
func (s *OpenAIGatewayService) smartReplacesLegacyForAccount(account *Account) bool {
	if s == nil || account == nil {
		return false
	}
	for _, id := range account.GroupIDs {
		group := id
		if s.smartReplacesLegacy(context.Background(), &group) {
			return true
		}
	}
	for _, group := range account.Groups {
		if group != nil && s.smartReplacesLegacy(context.Background(), &group.ID) {
			return true
		}
	}
	return false
}

// Every component here is fixed-width or an opaque digest. Never put prompts,
// raw client session IDs, credentials or upstream URLs in Redis or log fields.
func smartToken(parts ...any) string {
	b, _ := json.Marshal(parts)
	v := sha256.Sum256(b)
	return hex.EncodeToString(v[:16])
}

type smartTTFTContextKey struct{}
type smartTTFTRequest struct {
	cfg                         smartTTFTConfig
	group                       int64
	platform, model, inbound    string
	scope, user, session, event string
	weak                        bool
	bodyBytes                   int
	bucket                      int
}

func smartRequestBucket(bodyBytes int) int {
	if bodyBytes >= 800000 {
		return 2
	}
	if bodyBytes >= 200000 {
		return 1
	}
	return 0
}
func (t *smartTTFTRequest) sessionKey() string {
	if t.session == "" {
		return ""
	}
	return t.scope + "s:" + t.session
}
func (t *smartTTFTRequest) route(a *Account, model string) (string, string) {
	if a == nil || a.ID <= 0 || a.Platform != t.platform || a.IsShadow() || (a.IsPoolMode() && !a.IsCustomErrorCodesEnabled()) {
		return "", ""
	}
	mapped := canonicalOpenAIAccountSchedulingModel(a, model)
	if !isOpenAITextModelForRateLimitGuard(mapped, defaultOpenAITextRateLimitGuardSettings()) {
		return "", ""
	}
	protocol := resolveUpstreamProtocol(a, t.inbound, mapped, nil)
	base, ok := smartTTFTBaseURL(a, protocol)
	if !ok {
		return "", ""
	}
	return smartToken(a.ID, base, protocol, mapped), protocol
}

// WithSmartTTFT is installed on selectionCtx only. It does not change the
// provider session, body, previous_response_id, file owner or billing identity.
func (s *OpenAIGatewayService) WithSmartTTFT(ctx context.Context, c *gin.Context, key *APIKey, sessionHash, model, inbound string, body []byte, eligible bool) context.Context {
	if !eligible || key == nil || key.ID <= 0 || key.UserID <= 0 || key.Group == nil || key.GroupID == nil || key.Group.ID != *key.GroupID || openAICompositePoolActive(ctx) {
		return ctx
	}
	platform := key.Group.Platform
	if platform != PlatformOpenAI && platform != PlatformDeepseek {
		return ctx
	}
	cfg, ok := s.smartForGroup(ctx, key.GroupID)
	if !ok || !isOpenAITextModelForRateLimitGuard(model, defaultOpenAITextRateLimitGuardSettings()) {
		return ctx
	}
	if _, pinned := FileOwnerPinFromContext(ctx); pinned || gjson.GetBytes(body, "previous_response_id").String() != "" || gjson.GetBytes(body, "conversation").Exists() || HasCompactionTriggerInInput(body) {
		return ctx
	}
	if inbound == APIProtocolChatCompletions && !gjson.GetBytes(body, "messages").Exists() && gjson.GetBytes(body, "input").Exists() {
		inbound = APIProtocolResponses
	}
	t := &smartTTFTRequest{cfg: cfg, group: *key.GroupID, platform: platform, model: strings.Clone(model), inbound: inbound, bodyBytes: len(body), bucket: smartRequestBucket(len(body)), event: rand.Text(), user: smartToken(key.UserID)}
	// Changing operating mode, action switches or epoch isolates all earlier decisions.
	t.scope = smartTTFTPrefix + smartToken(t.group, platform, model, inbound, cfg.DryRun, cfg.Channel, cfg.Probe, cfg.StrictDS, cfg.Epoch) + ":"
	if sessionHash != "" {
		t.session = smartToken(key.UserID, key.ID, sessionHash)
		t.weak = explicitOpenAIRequestSessionID(c, body) == "" && !(inbound == APIProtocolAnthropic && ClaudeCodeSessionIDFromHeader(c) != "")
	}
	return context.WithValue(ctx, smartTTFTContextKey{}, t)
}

func smartRequest(ctx context.Context) *smartTTFTRequest {
	if ctx == nil {
		return nil
	}
	t, _ := ctx.Value(smartTTFTContextKey{}).(*smartTTFTRequest)
	return t
}

// ObserveSmartTTFT is called exactly once on the final successful HTTP path,
// not from RecordUsage: interrupted streams can legitimately carry billable usage.
func (s *OpenAIGatewayService) ObserveSmartTTFT(ctx context.Context, c *gin.Context, a *Account, model string, r *OpenAIForwardResult, forwardErr error) {
	t := smartRequest(ctx)
	if t == nil || forwardErr != nil || ctx.Err() != nil || c == nil || c.Writer == nil || c.Writer.Status() >= 400 || GetOpsCyberPolicy(c) != nil || GetOpsOpenAISafety(c) != nil || len(GetOpsStreamErrors(c)) != 0 || !smartValidResult(r) {
		return
	}
	route, protocol := t.route(a, model)
	if route == "" {
		return
	}
	if t.cfg.Probe && !t.cfg.DryRun {
		s.scheduleSmartTTFTProbe(t, a.ID, model, route, protocol)
	}
	now := time.Now()
	sample := smartSample{ID: t.event, User: t.user, Session: t.session, At: now.UnixMilli(), Start: now.Add(-r.Duration).UnixMilli(), MS: *r.FirstTokenMs}
	effort := ""
	if r.RequestedReasoningEffort != nil {
		effort = strings.ToLower(strings.TrimSpace(*r.RequestedReasoningEffort))
	}
	if effort == "" && r.ReasoningEffort != nil {
		effort = strings.ToLower(strings.TrimSpace(*r.ReasoningEffort))
	}
	sample.High = effort == "high" || effort == "xhigh" || effort == "max" || effort == "persistent"
	if t.weak {
		sample.Session = ""
	} // Content fallbacks never count as independent sessions.
	accountID, tokens := a.ID, r.Usage.InputTokens
	if sample.MS > 60000 {
		slog.Warn("smart_ttft_severe", "group_id", t.group, "account_id", accountID, "model", t.model, "bucket", smartBucket(tokens), "ttft_ms", sample.MS, "dry_run", t.cfg.DryRun)
	}
	if s.smartTTFT.writes.Add(1) > 16 {
		s.smartTTFT.writes.Add(-1)
		s.smartTTFT.warn("sample_capacity")
		return
	}
	go func() {
		defer s.smartTTFT.writes.Add(-1)
		tx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
		defer cancel()
		if err := t.record(tx, s.smartCache(), route, accountID, tokens, sample); err != nil {
			s.smartTTFT.warn("sample_update")
		}
	}()
}

// ObserveSmartTTFTFailure records a failed upstream attempt (524, timeout,
// first-output timeout, or 5xx) as short-lived smart health evidence. The
// request-local timeout/failover handles the current request; this evidence
// protects the next request ("continue") when the client has already gone away.
func (s *OpenAIGatewayService) ObserveSmartTTFTFailure(ctx context.Context, c *gin.Context, a *Account, model string, err error) {
	status, ok := smartTTFTFailureStatus(err)
	if !ok {
		return
	}
	s.ObserveSmartTTFTFailureStatus(ctx, c, a, model, status)
}

// ObserveSmartTTFTFailureStatus records a known failed upstream attempt even
// when the service could not return an UpstreamFailoverError (for example an
// in-stream/after-output 502 fallback). These failures are still useful for
// future routing: they must not re-enable failover of the current committed
// stream, but they should steer the next request away from the failed route.
func (s *OpenAIGatewayService) ObserveSmartTTFTFailureStatus(ctx context.Context, c *gin.Context, a *Account, model string, status int) {
	if s == nil || a == nil {
		return
	}
	if status != http.StatusRequestTimeout && status != http.StatusGatewayTimeout && status < http.StatusInternalServerError {
		return
	}
	t := smartRequest(ctx)
	if t == nil {
		return
	}
	route, _ := t.route(a, model)
	if route == "" {
		return
	}
	if s.smartTTFT.writes.Add(1) > 16 {
		s.smartTTFT.writes.Add(-1)
		s.smartTTFT.warn("failure_capacity")
		return
	}
	now := time.Now()
	const failureMS = 60001 // one severe failure sample; session evidence is immediate
	sample := smartSample{
		ID:      t.event + ":fail:" + smartToken(route, a.ID),
		User:    t.user,
		Session: t.session,
		At:      now.UnixMilli(),
		Start:   now.Add(-time.Duration(failureMS) * time.Millisecond).UnixMilli(),
		MS:      failureMS,
		Failure: true,
	}
	if t.weak {
		sample.Session = ""
	}
	tokens := 1
	switch t.bucket {
	case 1:
		tokens = 50000
	case 2:
		tokens = 200000
	}
	go func() {
		defer s.smartTTFT.writes.Add(-1)
		tx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
		defer cancel()
		if err := t.record(tx, s.smartCache(), route, a.ID, tokens, sample); err != nil {
			s.smartTTFT.warn("failure_update")
		}
	}()
}

func smartTTFTFailureStatus(err error) (int, bool) {
	if err == nil {
		return 0, false
	}
	var failoverErr *UpstreamFailoverError
	if errors.As(err, &failoverErr) && failoverErr != nil {
		switch {
		case failoverErr.StatusCode >= http.StatusInternalServerError,
			failoverErr.StatusCode == http.StatusRequestTimeout,
			failoverErr.StatusCode == http.StatusGatewayTimeout:
			return failoverErr.StatusCode, true
		}
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return http.StatusGatewayTimeout, true
	}
	return 0, false
}

func smartValidResult(r *OpenAIForwardResult) bool {
	return r != nil && r.Stream && !r.OpenAIWSMode && !r.ClientDisconnect && r.FirstTokenMs != nil && *r.FirstTokenMs > 0 && int64(*r.FirstTokenMs) <= r.Duration.Milliseconds() && r.Usage.InputTokens > 0 && r.Usage.OutputTokens > 0 && r.Usage.ImageInputTokens == 0 && r.Usage.ImageOutputTokens == 0 && r.Usage.SafetyTokens == 0 && r.ImageCount == 0 && !r.ImageEndpoint && r.VideoCount == 0 && !r.DeepseekToolsBilling && r.AudioUsage == nil && len(r.TurnUsages) <= 1 && (r.UpstreamTerminalEvent == "" || r.UpstreamTerminalEvent == "response.completed" || r.UpstreamTerminalEvent == "response.done")
}
