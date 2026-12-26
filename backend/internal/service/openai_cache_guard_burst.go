package service

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
)

// OpenAI 缓存命中守卫 burst（v3，2026-12-26）：会话级连续异常 → 账号 30 分钟临时停调循环。
//
// 背景：2026-12-26 用户 3021168255@qq.com 在 1-huablog-0.085-焚诀-sos（1142）上的
// deepseek-harness 会话，每一轮未命中输入稳定在 16–20k，且每一轮都满足
// `本轮缓存读取 = 上一轮总输入 − 16258`（上一轮提示词的最后 16258 token 永远不被复用）；
// 同一会话切到 1123（tcboys）后从第二轮起完全命中，说明是上游不缓存尾部而不是客户端内容在变。
// v2 账号级窗口只在 13:04:57 暂停过一次，恢复后 14:09 的会话又跑满 16 轮没有被再次暂停。
//
// 规则：
//   - 判定单元：同一 (账号, 模型, session) 的 warm 请求（跳过会话首轮、空闲超过 idle_gap 的首轮）；
//   - 单轮异常：cache_read > 0（完全没缓存不算）且 未命中输入 ≥ burst_min_uncached_tokens
//     且 单轮命中率 cache_read/(input+cache_read+cache_creation) < burst_max_hit_rate；
//   - 连续 burst_turns 轮异常 → 账号临时停调 burst_temp_unsched_seconds（默认 30 分钟，自动恢复）；
//   - 停调期间不重复触发；恢复后按新流量重新计数，再连续 burst_turns 轮异常就再停，循环；
//   - 永不写 schedulable=false（不硬停）；不新增数据库表/列，只复用 accounts.temp_unschedulable_until。
//
// 与 v2 账号级口径并存：v2 仍按 7 天窗口做首次临时停调；account_hard_stop_enabled=false 时
// v2 不再硬停，并在首次临时停调后清空窗口（恢复后用新证据重新评估）。

// OpenAICacheGuardBurstCache 是 burst 规则需要的 Redis 能力（可选接口，由 repository 层的
// *tempUnschedCache 实现，通过类型断言接入，零 DI 改动；未实现时该规则静默不生效）。
type OpenAICacheGuardBurstCache interface {
	// RecordOpenAICacheGuardBurstTurn 记录一轮并返回 (warm, run)。
	// 非 warm（会话首轮或空闲超过 idleGap）时 run 归零；qualifies 为 true 时 run+1，
	// 达到 resetAtTurns 时在脚本内归零并返回该值（同一会话需要重新累计才会再次触发）。
	RecordOpenAICacheGuardBurstTurn(
		ctx context.Context,
		accountID int64,
		modelKey, sessionID string,
		qualifies bool,
		nowUnix int64,
		idleGapSeconds, resetAtTurns, ttlSeconds int,
	) (warm bool, run int, err error)
	// TryAcquireOpenAICacheGuardBurstPause 抢占账号的停调去重标记（停调期内只允许一次）。
	TryAcquireOpenAICacheGuardBurstPause(ctx context.Context, accountID int64, ttlSeconds int) (bool, error)
	DeleteOpenAICacheGuardBurstPause(ctx context.Context, accountID int64) error
}

// openAICacheGuardBurstTurnQualifies 是单轮判定的纯函数。
//   - 完全没缓存（cache_read <= 0）不算异常；
//   - 未命中输入不足 burst_min_uncached_tokens 不算「长输入」；
//   - 单轮命中率 ≥ burst_max_hit_rate 不算「缓存低」（等于阈值也不触发）。
func openAICacheGuardBurstTurnQualifies(uncachedTokens, cacheReadTokens, promptTokens int64, cfg openAICacheGuardSettings) (hitRate float64, qualifies bool) {
	if promptTokens <= 0 || cacheReadTokens <= 0 {
		return 0, false
	}
	hitRate = openAICacheGuardHitRate(cacheReadTokens, promptTokens)
	return hitRate, uncachedTokens >= int64(cfg.BurstMinUncachedTokens) && hitRate < cfg.BurstMaxHitRate
}

func openAICacheGuardBurstReason(event openAICacheGuardEvent, cfg openAICacheGuardSettings) string {
	return fmt.Sprintf(
		"openai_cache_guard_burst:turns=%d;uncached>=%d;hit<%.2f%%;model=%s;session=%s",
		cfg.BurstTurns,
		cfg.BurstMinUncachedTokens,
		cfg.BurstMaxHitRate*100,
		strings.TrimSpace(event.model),
		openAICacheGuardSessionIDHash(event.sessionID),
	)
}

// processOpenAICacheGuardBurst 记录一轮并在连续异常达到阈值时临时停调账号 30 分钟。
// Redis/DB 故障一律 fail-open（不写库、不留去重标记）。
func (rt *openAICacheGuardRuntime) processOpenAICacheGuardBurst(event openAICacheGuardEvent, cfg openAICacheGuardSettings) {
	if !cfg.BurstEnabled || event.rl == nil || event.rl.tempUnschedCache == nil {
		return
	}
	cache, ok := event.rl.tempUnschedCache.(OpenAICacheGuardBurstCache)
	if !ok || cache == nil {
		return
	}

	hitRate, qualifies := openAICacheGuardBurstTurnQualifies(event.uncachedTokens, event.cacheReadTokens, event.promptTokens, cfg)
	now := openAICacheGuardNow()
	nowUnix := now.Unix()

	ctx, cancel := context.WithTimeout(context.Background(), openAICacheGuardRedisTimeout)
	defer cancel()

	warm, run, err := cache.RecordOpenAICacheGuardBurstTurn(
		ctx,
		event.accountID,
		event.model,
		event.sessionID,
		qualifies,
		nowUnix,
		int(cfg.IdleGap.Seconds()),
		cfg.BurstTurns,
		int(cfg.SessionTTL.Seconds()),
	)
	if err != nil {
		rt.logCacheError("record_burst_turn", err)
		return
	}
	if !warm || run < cfg.BurstTurns {
		return
	}

	attrs := []any{
		"account_id", event.accountID,
		"model", event.model,
		"session_id_hash", openAICacheGuardSessionIDHash(event.sessionID),
		"turns", run,
		"uncached_tokens", event.uncachedTokens,
		"prompt_tokens", event.promptTokens,
		"cache_read_tokens", event.cacheReadTokens,
		"cache_hit_rate", hitRate,
		"burst_turns", cfg.BurstTurns,
		"burst_min_uncached_tokens", cfg.BurstMinUncachedTokens,
		"burst_max_hit_rate", cfg.BurstMaxHitRate,
		"dry_run", cfg.BurstDryRun,
	}
	if cfg.BurstDryRun {
		slog.Info("openai_cache_guard_burst_would_pause", attrs...)
		return
	}
	if event.rl.accountRepo == nil {
		slog.Warn("openai_cache_guard_burst_write_failed", "account_id", event.accountID, "reason", "account_repo_unavailable")
		return
	}

	// 最低可用账号保护：停调后该模型可调度账号数不能少于 burst_min_available_accounts。
	if cfg.BurstMinAvailableAccounts > 0 {
		if counter, ok := event.rl.accountRepo.(openAITextGuardSchedulableCounter); ok {
			availCtx, availCancel := context.WithTimeout(context.Background(), openAICacheGuardDBTimeout)
			available, availErr := counter.CountOpenAITextGuardSchedulableAccounts(availCtx, event.model)
			availCancel()
			if availErr != nil {
				slog.Warn("openai_cache_guard_burst_availability_check_failed", "account_id", event.accountID, "model", event.model, "error", availErr)
				return
			}
			if available-1 < cfg.BurstMinAvailableAccounts {
				slog.Info("openai_cache_guard_burst_skipped", "reason", "min_available_accounts",
					"account_id", event.accountID, "model", event.model,
					"available", available, "min_available", cfg.BurstMinAvailableAccounts)
				return
			}
		}
	}

	acquired, err := cache.TryAcquireOpenAICacheGuardBurstPause(ctx, event.accountID, int(cfg.BurstTempUnsched.Seconds()))
	if err != nil {
		rt.logCacheError("acquire_burst_pause", err)
		return
	}
	if !acquired {
		slog.Info("openai_cache_guard_burst_skipped", "reason", "already_paused", "account_id", event.accountID, "model", event.model)
		return
	}
	release := func() {
		if delErr := cache.DeleteOpenAICacheGuardBurstPause(ctx, event.accountID); delErr != nil {
			rt.logCacheError("delete_burst_pause", delErr)
		}
	}

	until := now.Add(cfg.BurstTempUnsched)
	reason := openAICacheGuardBurstReason(event, cfg)
	dbCtx, dbCancel := context.WithTimeout(context.Background(), openAICacheGuardDBTimeout)
	defer dbCancel()
	if err := event.rl.accountRepo.SetTempUnschedulable(dbCtx, event.accountID, until, reason); err != nil {
		slog.Warn("openai_cache_guard_burst_write_failed", "account_id", event.accountID, "stage", "temp_unsched", "error", err)
		release()
		return
	}
	if state := tempUnschedStateFromStoredReason(reason, until.Unix()); state != nil {
		if cacheErr := event.rl.tempUnschedCache.SetTempUnsched(ctx, event.accountID, state); cacheErr != nil {
			slog.Warn("openai_cache_guard_burst_temp_unsched_cache_failed", "account_id", event.accountID, "error", cacheErr)
		}
	}
	slog.Warn("openai_cache_guard_burst_temp_unsched", append(attrs, "until", until.UTC(), "reason", reason)...)
}
