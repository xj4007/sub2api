package repository

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/Wei-Shaw/sub2api/internal/service"
)

// SetModelRateLimitIfLater 原子地延长某个账号某个模型的模型级冷却，且绝不缩短其他
// 机制（model-not-found、显式 scope=model 的临时停调规则、Spark/图片等）已经写入的
// 更长冷却。
//
// 与 SetModelRateLimit 的差别只在 WHERE 条件：仅当已存的 rate_limit_reset_at 缺失、
// 非法或严格早于 resetAt 时才写入；相等时不更新，从而保留既有 reason/provenance。
// payload、scheduler outbox 与本实例调度快照同步行为与 SetModelRateLimit 保持一致。
//
// 返回 updated=true 表示本次调用写入了冷却；false 表示账号不存在或已有不更早的冷却
// （此时只刷新本实例调度快照，不发 outbox）。
//
// 该方法目前只供 OpenAI 文本模型限流守卫（openai_text_ratelimit_guard.go）在请求失败
// 处理路径上调用，不在事务上下文中使用；事务上下文会通过 accountTransactionScope
// 自动切换到事务客户端。
func (r *accountRepository) SetModelRateLimitIfLater(ctx context.Context, id int64, scope string, resetAt time.Time, reason string) (bool, error) {
	scope = strings.TrimSpace(scope)
	if scope == "" {
		return false, nil
	}
	if scoped := r.accountTransactionScope(ctx); scoped != r {
		return scoped.SetModelRateLimitIfLater(ctx, id, scope, resetAt, reason)
	}

	now := time.Now().UTC()
	payload := map[string]string{
		"rate_limited_at":     now.Format(time.RFC3339),
		"rate_limit_reset_at": resetAt.UTC().Format(time.RFC3339),
	}
	if value := strings.TrimSpace(reason); value != "" {
		payload["reason"] = value
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return false, err
	}

	// CASE 保证只有匹配 RFC3339 前缀的值才会被 cast 成 timestamptz，避免历史脏数据
	// 让整条 UPDATE 报错；脏值按“可覆盖”处理，不让它永久阻塞冷却写入。
	result, err := r.sql.ExecContext(
		ctx,
		`UPDATE accounts SET
			extra = jsonb_set(
				jsonb_set(COALESCE(extra, '{}'::jsonb), '{model_rate_limits}'::text[], COALESCE(extra->'model_rate_limits', '{}'::jsonb), true),
				ARRAY['model_rate_limits', $1]::text[],
				$2::jsonb,
				true
			),
			updated_at = NOW()
		WHERE id = $3 AND deleted_at IS NULL
			AND CASE
				WHEN NULLIF(extra->'model_rate_limits'->$1->>'rate_limit_reset_at', '') IS NULL THEN TRUE
				WHEN (extra->'model_rate_limits'->$1->>'rate_limit_reset_at') ~ '^[0-9]{4}-[0-9]{2}-[0-9]{2}T' THEN
					(extra->'model_rate_limits'->$1->>'rate_limit_reset_at')::timestamptz < $4::timestamptz
				ELSE TRUE
			END`,
		scope,
		raw,
		id,
		resetAt.UTC(),
	)
	if err != nil {
		return false, err
	}

	affected, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	if affected == 0 {
		// 账号已删除，或本实例尚未观察到别处写入的更晚冷却：只刷新本地调度快照。
		r.syncSchedulerAccountSnapshot(ctx, id)
		return false, nil
	}
	if err := enqueueSchedulerOutbox(ctx, r.sql, service.SchedulerOutboxEventAccountChanged, &id, nil, nil); err != nil {
		logger.LegacyPrintf("repository.account", "[SchedulerOutbox] enqueue model rate limit if later failed: account=%d err=%v", id, err)
	}
	r.syncSchedulerAccountSnapshot(ctx, id)
	return true, nil
}
