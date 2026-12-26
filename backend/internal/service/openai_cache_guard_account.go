package service

import (
	"context"
	"fmt"
	"log/slog"
	"math"
	"time"
)

// OpenAI 缓存命中守卫 v2（账号级口径）。
//
// v1 按 (账号, 模型, 会话) 前 N 次请求累计判定，单个会话即可停掉整个账号。
// 线上回放（2026-12-01 至 12-20，组 5 共 25 个账号、14.2 万笔有效请求）显示该口径会误停
// 缓存最好的账号：冷启动被计入累计、token 加权被单笔大未命中主导、单会话即可停号。
// v2 改为账号级 warm 样本滑窗：
//
//   - 只统计 warm 请求：跳过会话首笔，以及同会话空闲超过 idle_gap 后的第一笔；
//   - 账号窗口内每个会话最多贡献 account_session_cap 笔，避免单个长会话主导；
//   - 样本门槛：至少 account_min_samples 笔且至少 account_min_sessions 个会话；
//   - 判定：加权命中率 < account_min_cache_hit_rate 且 低命中占比 >= account_min_low_fraction；
//   - 动作分级：第一次达标先临时停调（自动恢复），confirm_seconds 之后复评仍达标才硬停；
//     account_hard_stop_enabled=false 时不硬停，并在首次临时停调后清空窗口（恢复后重新累积证据）。
//
// 会话级判定在 v2 模式下只输出 openai_cache_guard_session_low_cache 告警，不再写库。

const openAICacheGuardV2BucketSeconds = 3600

// openAICacheGuardV2StoppedSuppress 是硬停后的抑制时长：在途样本不会立刻重新分级，
// 人工恢复调度后也有一个小时的观察期。
const openAICacheGuardV2StoppedSuppress = time.Hour

// openAICacheGuardNow 是可注入的时钟，仅供测试推进时间。
var openAICacheGuardNow = time.Now

// OpenAICacheGuardAccountSnapshot 是账号级滑窗内的累计结果。
type OpenAICacheGuardAccountSnapshot struct {
	Samples         int
	PromptTokens    int64
	CacheReadTokens int64
	LowHitSamples   int
	Sessions        int
}

// OpenAICacheGuardAccountCache 是 v2 账号级口径需要的 Redis 能力（可选接口，由
// repository 层的 *tempUnschedCache 实现，通过类型断言接入，不改 DI）。
type OpenAICacheGuardAccountCache interface {
	// RecordOpenAICacheGuardAccountSample 记录一笔样本。warm 表示本次不是冷启动；
	// counted 表示本次是否计入账号窗口（冷启动或超过会话封顶时不计入）。
	RecordOpenAICacheGuardAccountSample(
		ctx context.Context,
		accountID int64,
		modelKey, sessionID string,
		promptTokens, cacheReadTokens, nowUnix int64,
		idleGapSeconds, sessionCap, lowPermille, sessionTTLSeconds, bucketTTLSeconds, sessionsTTLSeconds, bucketSeconds int,
	) (warm bool, counted bool, err error)
	GetOpenAICacheGuardAccountWindow(
		ctx context.Context,
		accountID, nowUnix int64,
		windowSeconds, bucketSeconds int,
	) (OpenAICacheGuardAccountSnapshot, error)
	// ResetOpenAICacheGuardAccountWindow 清空账号窗口内的小时桶与会话集合，
	// 硬停后重新启用调度时必须重新累积证据。
	ResetOpenAICacheGuardAccountWindow(ctx context.Context, accountID, nowUnix int64, windowSeconds, bucketSeconds int) error
	// SetOpenAICacheGuardAccountStopped 在硬停后短暂抑制再次分级，避免在途样本立刻重新触发。
	SetOpenAICacheGuardAccountStopped(ctx context.Context, accountID int64, ttlSeconds int) error
	IsOpenAICacheGuardAccountStopped(ctx context.Context, accountID int64) (bool, error)
	GetOpenAICacheGuardAccountPending(ctx context.Context, accountID int64) (int64, bool, error)
	SetOpenAICacheGuardAccountPending(ctx context.Context, accountID, atUnix int64, ttlSeconds int) error
	DeleteOpenAICacheGuardAccountPending(ctx context.Context, accountID int64) error
	TryAcquireOpenAICacheGuardAccountEval(ctx context.Context, accountID int64, ttlSeconds int) (bool, error)
}

func openAICacheGuardAccountCacheFor(rl *RateLimitService) OpenAICacheGuardAccountCache {
	if rl == nil {
		return nil
	}
	cache, ok := rl.tempUnschedCache.(OpenAICacheGuardAccountCache)
	if !ok || cache == nil {
		return nil
	}
	return cache
}

// openAICacheGuardLowPermille 把命中率阈值转成千分比整数，供 Lua 用整数比较。
func openAICacheGuardLowPermille(rate float64) int {
	permille := int(math.Round(rate * 1000))
	if permille < 0 {
		return 0
	}
	if permille > 1000 {
		return 1000
	}
	return permille
}

// shouldStopOpenAICacheGuardAccount 是 v2 的纯判定函数：样本不足、完全没有缓存、
// 命中率达标或低命中占比不足时都不触发。
func shouldStopOpenAICacheGuardAccount(
	snapshot OpenAICacheGuardAccountSnapshot,
	cfg openAICacheGuardSettings,
) (hitRate, lowFraction float64, stop bool) {
	if snapshot.Samples < cfg.AccountMinSamples || snapshot.Sessions < cfg.AccountMinSessions || snapshot.PromptTokens <= 0 {
		return 0, 0, false
	}
	// 窗口内完全没有缓存读取视为正常（与 v1 一致），不按低缓存停号。
	if snapshot.CacheReadTokens <= 0 {
		return 0, 0, false
	}
	hitRate = float64(snapshot.CacheReadTokens) / float64(snapshot.PromptTokens)
	lowFraction = float64(snapshot.LowHitSamples) / float64(snapshot.Samples)
	return hitRate, lowFraction, hitRate < cfg.AccountMinCacheHitRate && lowFraction >= cfg.AccountMinLowFraction
}

func openAICacheGuardAccountReason(hitRate, lowFraction float64, snapshot OpenAICacheGuardAccountSnapshot, cfg openAICacheGuardSettings) string {
	return fmt.Sprintf(
		"openai_cache_guard_v2:hit=%.2f%%;low=%.2f%%;samples=%d;sessions=%d;window=%dh",
		hitRate*100, lowFraction*100, snapshot.Samples, snapshot.Sessions, int(cfg.AccountWindow.Hours()),
	)
}

// processOpenAICacheGuardAccount 记录一笔账号级样本并按需评估窗口。
func (rt *openAICacheGuardRuntime) processOpenAICacheGuardAccount(event openAICacheGuardEvent, cfg openAICacheGuardSettings) {
	cache := openAICacheGuardAccountCacheFor(event.rl)
	if cache == nil {
		slog.Warn("openai_cache_guard_v2_cache_unavailable", "account_id", event.accountID)
		return
	}

	now := openAICacheGuardNow()
	nowUnix := now.Unix()
	windowSeconds := int(cfg.AccountWindow.Seconds())

	recordCtx, recordCancel := context.WithTimeout(context.Background(), openAICacheGuardRedisTimeout)
	_, counted, err := cache.RecordOpenAICacheGuardAccountSample(
		recordCtx,
		event.accountID,
		event.model,
		event.sessionID,
		event.promptTokens,
		event.cacheReadTokens,
		nowUnix,
		int(cfg.IdleGap.Seconds()),
		cfg.AccountSessionCap,
		openAICacheGuardLowPermille(cfg.AccountLowHitRate),
		windowSeconds,
		windowSeconds+openAICacheGuardV2BucketSeconds,
		windowSeconds+openAICacheGuardV2BucketSeconds,
		openAICacheGuardV2BucketSeconds,
	)
	recordCancel()
	if err != nil {
		rt.logCacheError("record_account_sample", err)
		return
	}
	if !counted {
		return
	}

	evalCtx, evalCancel := context.WithTimeout(context.Background(), openAICacheGuardEvalTimeout)
	defer evalCancel()

	acquired, err := cache.TryAcquireOpenAICacheGuardAccountEval(evalCtx, event.accountID, int(cfg.EvalInterval.Seconds()))
	if err != nil {
		rt.logCacheError("acquire_account_eval", err)
		return
	}
	if !acquired {
		return
	}

	if stopped, stopErr := cache.IsOpenAICacheGuardAccountStopped(evalCtx, event.accountID); stopErr != nil {
		rt.logCacheError("read_account_stopped", stopErr)
		return
	} else if stopped {
		return
	}

	snapshot, err := cache.GetOpenAICacheGuardAccountWindow(evalCtx, event.accountID, nowUnix, windowSeconds, openAICacheGuardV2BucketSeconds)
	if err != nil {
		rt.logCacheError("read_account_window", err)
		return
	}
	hitRate, lowFraction, stop := shouldStopOpenAICacheGuardAccount(snapshot, cfg)
	pendingAt, hasPending, err := cache.GetOpenAICacheGuardAccountPending(evalCtx, event.accountID)
	if err != nil {
		rt.logCacheError("read_account_pending", err)
		return
	}

	if !stop {
		if hasPending {
			if delErr := cache.DeleteOpenAICacheGuardAccountPending(evalCtx, event.accountID); delErr != nil {
				rt.logCacheError("delete_account_pending", delErr)
			}
		}
		return
	}

	attrs := []any{
		"account_id", event.accountID,
		"samples", snapshot.Samples,
		"sessions", snapshot.Sessions,
		"prompt_tokens", snapshot.PromptTokens,
		"cache_read_tokens", snapshot.CacheReadTokens,
		"low_hit_samples", snapshot.LowHitSamples,
		"cache_hit_rate", hitRate,
		"low_hit_fraction", lowFraction,
		"min_cache_hit_rate", cfg.AccountMinCacheHitRate,
		"min_low_fraction", cfg.AccountMinLowFraction,
		"window_seconds", windowSeconds,
		"pending", hasPending,
		"dry_run", cfg.DryRun,
	}
	if cfg.DryRun {
		slog.Info("openai_cache_guard_v2_would_stop", attrs...)
		return
	}
	if event.rl.accountRepo == nil {
		slog.Warn("openai_cache_guard_v2_write_failed", "account_id", event.accountID, "reason", "account_repo_unavailable")
		return
	}

	// 第二次确认：距离第一次达标已超过 confirm_seconds 且窗口仍然达标，才硬停。
	// account_hard_stop_enabled=false 时不硬停：保持「首次临时停调 + 等待窗口恢复」的循环。
	if hasPending && nowUnix-pendingAt >= int64(cfg.ConfirmAfter.Seconds()) && cfg.AccountHardStopEnabled {
		dbCtx, dbCancel := context.WithTimeout(context.Background(), openAICacheGuardDBTimeout)
		defer dbCancel()
		if err := event.rl.accountRepo.SetSchedulable(dbCtx, event.accountID, false); err != nil {
			slog.Warn("openai_cache_guard_v2_write_failed", "account_id", event.accountID, "error", err)
			return
		}
		if delErr := cache.DeleteOpenAICacheGuardAccountPending(evalCtx, event.accountID); delErr != nil {
			rt.logCacheError("delete_account_pending", delErr)
		}
		// 硬停后清空窗口：人工恢复调度后必须重新累积证据，不会被停调前的样本立刻再次判停。
		if resetErr := cache.ResetOpenAICacheGuardAccountWindow(evalCtx, event.accountID, nowUnix, windowSeconds, openAICacheGuardV2BucketSeconds); resetErr != nil {
			rt.logCacheError("reset_account_window", resetErr)
		}
		if stopErr := cache.SetOpenAICacheGuardAccountStopped(evalCtx, event.accountID, int(openAICacheGuardV2StoppedSuppress.Seconds())); stopErr != nil {
			rt.logCacheError("set_account_stopped", stopErr)
		}
		slog.Warn("openai_cache_guard_v2_account_stopped", attrs...)
		return
	}
	if hasPending {
		// 仍在确认窗口内，等待下一次评估。
		return
	}

	// 第一次达标：先临时停调（自动恢复），并记下待确认时间。
	until := now.Add(cfg.TempUnschedDuration)
	reason := openAICacheGuardAccountReason(hitRate, lowFraction, snapshot, cfg)
	dbCtx, dbCancel := context.WithTimeout(context.Background(), openAICacheGuardDBTimeout)
	defer dbCancel()
	if err := event.rl.accountRepo.SetTempUnschedulable(dbCtx, event.accountID, until, reason); err != nil {
		slog.Warn("openai_cache_guard_v2_write_failed", "account_id", event.accountID, "stage", "temp_unsched", "error", err)
		return
	}
	if event.rl.tempUnschedCache != nil {
		if state := tempUnschedStateFromStoredReason(reason, until.Unix()); state != nil {
			if cacheErr := event.rl.tempUnschedCache.SetTempUnsched(evalCtx, event.accountID, state); cacheErr != nil {
				slog.Warn("openai_cache_guard_v2_temp_unsched_cache_failed", "account_id", event.accountID, "error", cacheErr)
			}
		}
	}
	pendingTTL := windowSeconds
	if !cfg.AccountHardStopEnabled {
		// 不硬停时待确认标记只保留一个停调周期：停调到点后下一次达标会再次临时停调（循环）。
		pendingTTL = int(cfg.TempUnschedDuration.Seconds())
	}
	if err := cache.SetOpenAICacheGuardAccountPending(evalCtx, event.accountID, nowUnix, pendingTTL); err != nil {
		rt.logCacheError("set_account_pending", err)
	}
	if !cfg.AccountHardStopEnabled {
		// 不硬停时清空窗口：恢复调度后必须用新证据重新评估，避免 7 天窗口里的旧样本
		// 让已恢复的账号长期处于「达标」状态。
		if resetErr := cache.ResetOpenAICacheGuardAccountWindow(evalCtx, event.accountID, nowUnix, windowSeconds, openAICacheGuardV2BucketSeconds); resetErr != nil {
			rt.logCacheError("reset_account_window", resetErr)
		}
	}
	slog.Warn("openai_cache_guard_v2_temp_unsched", append(attrs, "until", until.UTC(), "reason", reason)...)
}
