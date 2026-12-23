package service

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"
)

// 模型指纹公开页 #26（DeepSeek官Key7折）糖果题守卫。
//
// 规则：该分组某个账号的糖果题答案明确不等于 21（有答案且 !=21）时，暂停该
// 账号该型号（deepseek-flash）的调度；之后每次主任务复检只重做糖果题，答对 21
// 立即恢复。其它分组与其它测试（指纹、鹈鹕图）不参与停调。
//
// 状态同样写 accounts.extra.model_rate_limits[model_integrity_candy_guard:<model>]，
// 是 account × model 级 scope（不写 accounts.schedulable，不影响该账号其它型号）。
// 该 scope 在 modelRateLimitKeysForRequest 里对所有平台挂载，deepseek 账号的
// IsSchedulableForModelWithContext 也会命中。
const (
	modelIntegrityCandyGuardScopePrefix = "model_integrity_candy_guard:"
	modelIntegrityCandyGuardReason      = "model_integrity_candy_guard"
)

func modelIntegrityCandyGuardScope(model string) string {
	model = strings.ToLower(strings.TrimSpace(model))
	if model == "" {
		return ""
	}
	return modelIntegrityCandyGuardScopePrefix + model
}

// handleModelIntegrityCandyGuardReport 处理 #26 糖果题守卫的上报。
//   - verdict=fail：明确答错 → 停调该账号该型号（已停调则刷新 TTL）。
//   - verdict=pass：复检答 21 → 解除该账号该型号的停调。
//
// 不套用最低可用账号保护（用户明确说不需要）：这个分组的账号都是官方渠道，理论上很稳。
func (s *RateLimitService) handleModelIntegrityCandyGuardReport(ctx context.Context, cfg openAIDegradeGuardConfig, req OpenAIDegradeGuardRequest) (OpenAIDegradeGuardResult, error) {
	if req.AccountID <= 0 {
		return OpenAIDegradeGuardResult{}, errors.New("account_id is required")
	}
	scope := modelIntegrityCandyGuardScope(req.Model)
	if scope == "" {
		return OpenAIDegradeGuardResult{}, errors.New("model is required")
	}
	account, err := s.accountRepo.GetByID(ctx, req.AccountID)
	if err != nil {
		return OpenAIDegradeGuardResult{}, err
	}
	held := account.isRateLimitActiveForKey(scope)
	switch strings.ToLower(strings.TrimSpace(req.Verdict)) {
	case "fail":
		if held {
			if cfg.DryRun {
				return OpenAIDegradeGuardResult{Action: "would_refresh"}, nil
			}
			if err := s.accountRepo.SetModelRateLimit(ctx, req.AccountID, scope, time.Now().Add(time.Duration(cfg.HoldTTLSeconds)*time.Second), modelIntegrityCandyGuardReason+":answer!=21"); err != nil {
				return OpenAIDegradeGuardResult{}, err
			}
			slog.Info("model_integrity_candy_guard_hold_refreshed", "account_id", req.AccountID, "model", req.Model)
			return OpenAIDegradeGuardResult{Action: "hold_refreshed"}, nil
		}
		if cfg.DryRun {
			return OpenAIDegradeGuardResult{Action: "would_hold"}, nil
		}
		if err := s.accountRepo.SetModelRateLimit(ctx, req.AccountID, scope, time.Now().Add(time.Duration(cfg.HoldTTLSeconds)*time.Second), modelIntegrityCandyGuardReason+":answer!=21"); err != nil {
			return OpenAIDegradeGuardResult{}, err
		}
		slog.Info("model_integrity_candy_guard_hold_applied", "account_id", req.AccountID, "model", req.Model)
		return OpenAIDegradeGuardResult{Action: "hold_applied"}, nil
	case "pass":
		if !held {
			return OpenAIDegradeGuardResult{Action: "noop"}, nil
		}
		if cfg.DryRun {
			return OpenAIDegradeGuardResult{Action: "would_release"}, nil
		}
		if err := s.accountRepo.ClearModelRateLimit(ctx, req.AccountID, scope); err != nil {
			return OpenAIDegradeGuardResult{}, err
		}
		slog.Info("model_integrity_candy_guard_released", "account_id", req.AccountID, "model", req.Model)
		return OpenAIDegradeGuardResult{Action: "released"}, nil
	default:
		return OpenAIDegradeGuardResult{}, errors.New("unknown model_integrity_candy_guard verdict")
	}
}
