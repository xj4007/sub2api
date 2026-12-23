package service

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"
)

// OpenAI 文本模型降智守卫（degrade guard）。
//
// 检测由本地 DSH 定时任务完成（Dubias 模型指纹）；检测结果通过内部 HTTP
// 入口上报到这里。这里的职责只有：
//  1. 检测到降智时，给 accounts.extra.model_rate_limits 写入一个独立 scope 的
//     模型级停调标记（不占用首字守卫的 model scope，也不写 accounts.schedulable）；
//  2. 复检恢复正常时，只清除这个独立 scope；
//  3. 用和首字守卫相同的可调度账号计数做“最低可用账号保护”（默认至少保留 2 个）。
//
// 状态存放：model_rate_limits[openai_degrade_guard:<model>]，reason 以
// openai_degrade_guard 开头。因为走既有 model_rate_limits 结构，
// IsSchedulableForModelWithContext / shouldClearStickySession / 优先级分档全都自动生效；
// 写库走 accountRepository.SetModelRateLimit / ClearModelRateLimit（带 scheduler outbox 与
// 本实例快照同步），不需要新的数据库表或 migration。

const (
	openAIDegradeGuardConfigKey               = "openai_degrade_guard:config"
	openAIDegradeGuardReason                  = "openai_degrade_guard"
	openAIDegradeGuardScopePrefix             = "openai_degrade_guard:"
	defaultOpenAIDegradeGuardMinAvailable     = 2
	defaultOpenAIDegradeGuardHoldTTLSeconds   = 86400
	openAIDegradeGuardConfigReadTimeout       = 200 * time.Millisecond
	openAIDegradeGuardSchedulableCountTimeout = 500 * time.Millisecond
)

var ErrOpenAIDegradeGuardUnauthorized = errors.New("openai degrade guard unauthorized")

type openAIDegradeGuardConfig struct {
	Enabled                      bool   `json:"enabled"`
	DryRun                       bool   `json:"dry_run"`
	APIToken                     string `json:"api_token"`
	MinAvailableAccountsPerModel int    `json:"min_available_accounts_per_model"`
	HoldTTLSeconds               int    `json:"hold_ttl_seconds"`
}

func defaultOpenAIDegradeGuardConfig() openAIDegradeGuardConfig {
	return openAIDegradeGuardConfig{
		Enabled:                      false,
		DryRun:                       true,
		MinAvailableAccountsPerModel: defaultOpenAIDegradeGuardMinAvailable,
		HoldTTLSeconds:               defaultOpenAIDegradeGuardHoldTTLSeconds,
	}
}

func normalizeOpenAIDegradeGuardConfig(cfg openAIDegradeGuardConfig) openAIDegradeGuardConfig {
	if cfg.MinAvailableAccountsPerModel <= 0 {
		cfg.MinAvailableAccountsPerModel = defaultOpenAIDegradeGuardMinAvailable
	}
	if cfg.HoldTTLSeconds <= 0 {
		cfg.HoldTTLSeconds = defaultOpenAIDegradeGuardHoldTTLSeconds
	}
	if cfg.HoldTTLSeconds < 60 {
		cfg.HoldTTLSeconds = 60
	}
	if cfg.HoldTTLSeconds > 7*24*3600 {
		cfg.HoldTTLSeconds = 7 * 24 * 3600
	}
	return cfg
}

// OpenAIDegradeGuardRequest is the body accepted by the local detector's internal endpoint.
type OpenAIDegradeGuardRequest struct {
	Token          string  `json:"token"`
	Action         string  `json:"action"` // "availability" | "report" | "report_unreachable"
	AccountID      int64   `json:"account_id,omitempty"`
	Model          string  `json:"model"`
	Verdict        string  `json:"verdict,omitempty"` // expected | known_degraded | other_model | inconclusive | error
	TopModel       string  `json:"top_model,omitempty"`
	TopProbability float64 `json:"top_probability,omitempty"`
	UsedOutputs    int     `json:"used_outputs,omitempty"`
	// report_unreachable：扩展测试连续多次请求上游仍失败（账号不可达）时使用。
	Reason   string `json:"reason,omitempty"`   // 受控短码，例如 "HTTP 524" / "timeout" / "connection"
	Attempts int    `json:"attempts,omitempty"` // 已尝试次数（含重试）
}

// OpenAIDegradeGuardResult is returned to the local detector for logging/decision.
type OpenAIDegradeGuardResult struct {
	Action       string `json:"action"`
	Available    int    `json:"available,omitempty"`
	MinAvailable int    `json:"min_available,omitempty"`
	CanScreen    bool   `json:"can_screen,omitempty"`
}

type openAIDegradeGuardConfigCache interface {
	GetOpenAIDegradeGuardConfig(ctx context.Context) (string, error)
}

func openAIDegradeGuardScope(model string) string {
	model = strings.ToLower(strings.TrimSpace(model))
	if model == "" {
		return ""
	}
	return openAIDegradeGuardScopePrefix + model
}

func openAIDegradeGuardReasonWithEvidence(topModel string, probability float64) string {
	topModel = strings.TrimSpace(topModel)
	if topModel == "" {
		return openAIDegradeGuardReason
	}
	return fmt.Sprintf("%s:top=%s;prob=%.4f", openAIDegradeGuardReason, topModel, probability)
}

func (s *RateLimitService) openAIDegradeGuardSettings(ctx context.Context) openAIDegradeGuardConfig {
	cfg := defaultOpenAIDegradeGuardConfig()
	if s == nil || s.tempUnschedCache == nil {
		return cfg
	}
	cache, ok := s.tempUnschedCache.(openAIDegradeGuardConfigCache)
	if !ok || cache == nil {
		return cfg
	}
	fetchCtx, cancel := context.WithTimeout(ctx, openAIDegradeGuardConfigReadTimeout)
	defer cancel()
	raw, err := cache.GetOpenAIDegradeGuardConfig(fetchCtx)
	if err != nil || strings.TrimSpace(raw) == "" {
		return cfg
	}
	var parsed openAIDegradeGuardConfig
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		slog.Warn("openai_degrade_guard_config_invalid", "error", err)
		return cfg
	}
	return normalizeOpenAIDegradeGuardConfig(parsed)
}

func (s *RateLimitService) countOpenAIDegradeGuardSchedulable(ctx context.Context, model string) (int, error) {
	if s == nil || s.accountRepo == nil {
		return 0, errors.New("account repository unavailable")
	}
	counter, ok := s.accountRepo.(openAITextGuardSchedulableCounter)
	if !ok || counter == nil {
		return 0, errors.New("schedulable account counter unavailable")
	}
	countCtx, cancel := context.WithTimeout(ctx, openAIDegradeGuardSchedulableCountTimeout)
	defer cancel()
	return counter.CountOpenAITextGuardSchedulableAccounts(countCtx, strings.TrimSpace(model))
}

func accountHasActiveDegradeGuard(account *Account, model string) bool {
	if account == nil {
		return false
	}
	scope := openAIDegradeGuardScope(model)
	if scope == "" {
		return false
	}
	return account.isRateLimitActiveForKey(scope)
}

// HandleOpenAIDegradeGuardRequest is called by the local detector through the internal
// (token-protected) HTTP endpoint. It only manages this guard's own model-rate-limit scope.
func (s *RateLimitService) HandleOpenAIDegradeGuardRequest(ctx context.Context, req OpenAIDegradeGuardRequest) (OpenAIDegradeGuardResult, error) {
	cfg := s.openAIDegradeGuardSettings(ctx)
	if !cfg.Enabled {
		return OpenAIDegradeGuardResult{Action: "disabled"}, nil
	}
	if cfg.APIToken == "" || subtle.ConstantTimeCompare([]byte(req.Token), []byte(cfg.APIToken)) != 1 {
		return OpenAIDegradeGuardResult{}, ErrOpenAIDegradeGuardUnauthorized
	}
	req.Model = strings.TrimSpace(req.Model)
	switch req.Action {
	case "availability":
		if req.Model == "" {
			return OpenAIDegradeGuardResult{}, errors.New("model is required for availability")
		}
		count, err := s.countOpenAIDegradeGuardSchedulable(ctx, req.Model)
		if err != nil {
			return OpenAIDegradeGuardResult{}, err
		}
		return OpenAIDegradeGuardResult{
			Action:       "availability",
			Available:    count,
			MinAvailable: cfg.MinAvailableAccountsPerModel,
			CanScreen:    count > cfg.MinAvailableAccountsPerModel,
		}, nil
	case "report":
		return s.handleOpenAIDegradeGuardReport(ctx, cfg, req)
	case "report_unreachable":
		return s.handleOpenAIDegradeGuardUnreachable(ctx, cfg, req)
	case "report_candy":
		return s.handleModelIntegrityCandyGuardReport(ctx, cfg, req)
	default:
		return OpenAIDegradeGuardResult{}, fmt.Errorf("unknown openai degrade guard action: %s", req.Action)
	}
}

func (s *RateLimitService) handleOpenAIDegradeGuardReport(ctx context.Context, cfg openAIDegradeGuardConfig, req OpenAIDegradeGuardRequest) (OpenAIDegradeGuardResult, error) {
	if req.AccountID <= 0 || req.Model == "" {
		return OpenAIDegradeGuardResult{}, errors.New("account_id and model are required")
	}
	account, err := s.accountRepo.GetByID(ctx, req.AccountID)
	if err != nil {
		return OpenAIDegradeGuardResult{}, err
	}
	scope := openAIDegradeGuardScope(req.Model)
	if scope == "" {
		return OpenAIDegradeGuardResult{}, errors.New("model is required")
	}
	held := accountHasActiveDegradeGuard(account, req.Model)

	switch req.Verdict {
	case "expected":
		if !held {
			return OpenAIDegradeGuardResult{Action: "noop", MinAvailable: cfg.MinAvailableAccountsPerModel}, nil
		}
		if cfg.DryRun {
			return OpenAIDegradeGuardResult{Action: "would_release", MinAvailable: cfg.MinAvailableAccountsPerModel}, nil
		}
		if err := s.accountRepo.ClearModelRateLimit(ctx, req.AccountID, scope); err != nil {
			return OpenAIDegradeGuardResult{}, err
		}
		slog.Info("openai_degrade_guard_released", "account_id", req.AccountID, "model", req.Model)
		return OpenAIDegradeGuardResult{Action: "released", MinAvailable: cfg.MinAvailableAccountsPerModel}, nil
	case "known_degraded", "other_model":
		if req.UsedOutputs < 3 {
			return OpenAIDegradeGuardResult{Action: "skipped_insufficient_evidence", MinAvailable: cfg.MinAvailableAccountsPerModel}, nil
		}
		if held {
			if cfg.DryRun {
				return OpenAIDegradeGuardResult{Action: "would_refresh", MinAvailable: cfg.MinAvailableAccountsPerModel}, nil
			}
			reason := openAIDegradeGuardReasonWithEvidence(req.TopModel, req.TopProbability)
			if err := s.accountRepo.SetModelRateLimit(ctx, req.AccountID, scope, time.Now().Add(time.Duration(cfg.HoldTTLSeconds)*time.Second), reason); err != nil {
				return OpenAIDegradeGuardResult{}, err
			}
			slog.Info("openai_degrade_guard_hold_refreshed", "account_id", req.AccountID, "model", req.Model, "top_model", req.TopModel)
			return OpenAIDegradeGuardResult{Action: "hold_refreshed", MinAvailable: cfg.MinAvailableAccountsPerModel}, nil
		}
		count, err := s.countOpenAIDegradeGuardSchedulable(ctx, req.Model)
		if err != nil {
			return OpenAIDegradeGuardResult{}, err
		}
		if count-1 < cfg.MinAvailableAccountsPerModel {
			slog.Info("openai_degrade_guard_skipped", "reason", "min_available_accounts", "account_id", req.AccountID, "model", req.Model, "available", count, "min_available", cfg.MinAvailableAccountsPerModel)
			return OpenAIDegradeGuardResult{Action: "skipped_min_available", Available: count, MinAvailable: cfg.MinAvailableAccountsPerModel}, nil
		}
		if cfg.DryRun {
			return OpenAIDegradeGuardResult{Action: "would_hold", Available: count, MinAvailable: cfg.MinAvailableAccountsPerModel}, nil
		}
		reason := openAIDegradeGuardReasonWithEvidence(req.TopModel, req.TopProbability)
		if err := s.accountRepo.SetModelRateLimit(ctx, req.AccountID, scope, time.Now().Add(time.Duration(cfg.HoldTTLSeconds)*time.Second), reason); err != nil {
			return OpenAIDegradeGuardResult{}, err
		}
		slog.Info("openai_degrade_guard_hold_applied", "account_id", req.AccountID, "model", req.Model, "top_model", req.TopModel, "available", count)
		return OpenAIDegradeGuardResult{Action: "hold_applied", Available: count, MinAvailable: cfg.MinAvailableAccountsPerModel}, nil
	case "inconclusive", "error":
		return OpenAIDegradeGuardResult{Action: "noop", MinAvailable: cfg.MinAvailableAccountsPerModel}, nil
	default:
		return OpenAIDegradeGuardResult{}, fmt.Errorf("unknown openai degrade guard verdict: %s", req.Verdict)
	}
}

// openAIDegradeGuardUnreachableCodes 是允许写进停调 reason 的失败短码白名单。
// 上游响应文案、密钥片段等一律收敛为 "error"，避免把不可信内容写进账号状态。
var openAIDegradeGuardUnreachableCodes = map[string]struct{}{
	"timeout": {}, "connection": {}, "non_json": {}, "too_large": {}, "bad_response": {}, "error": {},
}

func sanitizeOpenAIDegradeGuardUnreachableCode(code string) string {
	code = strings.TrimSpace(code)
	if len(code) == 8 && strings.HasPrefix(code, "HTTP ") {
		digits := true
		for _, r := range code[5:] {
			if r < '0' || r > '9' {
				digits = false
				break
			}
		}
		if digits {
			return code
		}
	}
	if _, ok := openAIDegradeGuardUnreachableCodes[code]; ok {
		return code
	}
	return "error"
}

// openAIDegradeGuardUnreachableReason 生成"上游不可达"停调 reason。
func openAIDegradeGuardUnreachableReason(code string, attempts int) string {
	code = sanitizeOpenAIDegradeGuardUnreachableCode(code)
	if attempts < 1 {
		attempts = 1
	}
	if attempts > 9 {
		attempts = 9
	}
	return fmt.Sprintf("%s:unreachable;attempts=%d;last=%s", openAIDegradeGuardReason, attempts, code)
}

// handleOpenAIDegradeGuardUnreachable 处理"账号上游不可达"上报：扩展测试（糖果题/鹈鹕图）
// 连续多次请求仍失败，且短请求探测也无法响应时，暂停该账号的该型号调度。
// 与指纹降智共用同一个独立 scope、最低可用账号保护和复检恢复路径。
func (s *RateLimitService) handleOpenAIDegradeGuardUnreachable(ctx context.Context, cfg openAIDegradeGuardConfig, req OpenAIDegradeGuardRequest) (OpenAIDegradeGuardResult, error) {
	if req.AccountID <= 0 || req.Model == "" {
		return OpenAIDegradeGuardResult{}, errors.New("account_id and model are required")
	}
	account, err := s.accountRepo.GetByID(ctx, req.AccountID)
	if err != nil {
		return OpenAIDegradeGuardResult{}, err
	}
	scope := openAIDegradeGuardScope(req.Model)
	if scope == "" {
		return OpenAIDegradeGuardResult{}, errors.New("model is required")
	}
	reason := openAIDegradeGuardUnreachableReason(req.Reason, req.Attempts)
	held := accountHasActiveDegradeGuard(account, req.Model)

	if held {
		if cfg.DryRun {
			return OpenAIDegradeGuardResult{Action: "would_refresh", MinAvailable: cfg.MinAvailableAccountsPerModel}, nil
		}
		if err := s.accountRepo.SetModelRateLimit(ctx, req.AccountID, scope, time.Now().Add(time.Duration(cfg.HoldTTLSeconds)*time.Second), reason); err != nil {
			return OpenAIDegradeGuardResult{}, err
		}
		slog.Info("openai_degrade_guard_unreachable_refreshed", "account_id", req.AccountID, "model", req.Model, "reason", reason)
		return OpenAIDegradeGuardResult{Action: "hold_refreshed", MinAvailable: cfg.MinAvailableAccountsPerModel}, nil
	}

	count, err := s.countOpenAIDegradeGuardSchedulable(ctx, req.Model)
	if err != nil {
		return OpenAIDegradeGuardResult{}, err
	}
	if count-1 < cfg.MinAvailableAccountsPerModel {
		slog.Info("openai_degrade_guard_unreachable_skipped", "reason", "min_available_accounts", "account_id", req.AccountID, "model", req.Model, "available", count, "min_available", cfg.MinAvailableAccountsPerModel)
		return OpenAIDegradeGuardResult{Action: "skipped_min_available", Available: count, MinAvailable: cfg.MinAvailableAccountsPerModel}, nil
	}
	if cfg.DryRun {
		return OpenAIDegradeGuardResult{Action: "would_hold", Available: count, MinAvailable: cfg.MinAvailableAccountsPerModel}, nil
	}
	if err := s.accountRepo.SetModelRateLimit(ctx, req.AccountID, scope, time.Now().Add(time.Duration(cfg.HoldTTLSeconds)*time.Second), reason); err != nil {
		return OpenAIDegradeGuardResult{}, err
	}
	slog.Info("openai_degrade_guard_unreachable_hold_applied", "account_id", req.AccountID, "model", req.Model, "reason", reason, "available", count)
	return OpenAIDegradeGuardResult{Action: "hold_applied", Available: count, MinAvailable: cfg.MinAvailableAccountsPerModel}, nil
}

// OpenAIDegradeGuardAPIToken returns the current internal api_token for the
// degrade-guard internal channel. It is shared with the model-integrity
// internal report endpoint so both use the same token and transport.
func (s *RateLimitService) OpenAIDegradeGuardAPIToken(ctx context.Context) string {
	return s.openAIDegradeGuardSettings(ctx).APIToken
}
