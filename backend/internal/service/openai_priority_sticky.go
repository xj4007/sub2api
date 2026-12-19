package service

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"strings"
	"time"
)

// 普通 session 粘性上限（2026-12-19）：
// 既有 sticky TTL 是 1h 且每个请求都会刷新，所以不能用 TTL 充当“已保留时长”。
// 这里在 Redis 单独记录“同一 session 首次绑定到当前账号的时间”，只有账号变化或
// 状态缺失时才重置；达到上限（30 分钟，减去确定性抖动）后，仅当最高档账号通过
// 主动探测才允许迁移到最高档。
const openAIPriorityStickyAgeKeyPrefix = "openai_priority_scheduler:sticky_age:"

func openAIPriorityStickyAgeKey(groupID int64, sessionHash string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(sessionHash)))
	return fmt.Sprintf("%s%d:%s", openAIPriorityStickyAgeKeyPrefix, groupID, hex.EncodeToString(sum[:16]))
}

// openAIPriorityStickyJitterOffsetMs 返回 [0, jitterSeconds] 内的确定性偏移，
// 对同一 session 稳定，避免大量会话在同一秒一起冷启动迁移。上限为 maxAge 的
// 一半（在配置归一化时保证），因此实际有效上限仍是 maxAge - offset。
func openAIPriorityStickyJitterOffsetMs(sessionHash string, groupID, accountID int64, jitterSeconds int) int64 {
	if jitterSeconds <= 0 {
		return 0
	}
	sum := sha256.Sum256([]byte(fmt.Sprintf("%d:%s:%d", groupID, strings.TrimSpace(sessionHash), accountID)))
	offsetSeconds := int64(binary.BigEndian.Uint64(sum[:8]) % uint64(jitterSeconds+1))
	return offsetSeconds * 1000
}

// openAIPriorityStickyCanAge 只允许“普通 session 粘性”做上限迁移。
// previous_response_id 强绑定永远保留；只有协议明确允许迁移（PreviousResponseCanMove）
// 的 previous response 请求才允许按普通地址决策。当前 OpenAI HTTP/WS 均不传
// PreviousResponseCanMove=true，因此带 previous_response_id 的请求保持原账号。
func (s *OpenAIGatewayService) openAIPriorityStickyCanAge(req OpenAIAccountScheduleRequest) bool {
	if strings.TrimSpace(req.SessionHash) == "" || req.StickyAccountID <= 0 {
		return false
	}
	if strings.TrimSpace(req.PreviousResponseID) != "" && !req.PreviousResponseCanMove {
		return false
	}
	return true
}

// openAIPriorityStickyAgeExpired 读取并续期 session 绑定起始时间，判断是否已达到
// 粘性上限。任何 Redis/解析错误都返回 false（保守保留旧粘性，不误迁移）。
func (s *OpenAIGatewayService) openAIPriorityStickyAgeExpired(
	ctx context.Context,
	cfg openAIPrioritySchedulerConfig,
	req OpenAIAccountScheduleRequest,
	stickyAccount *Account,
	nowMs int64,
) bool {
	if stickyAccount == nil || cfg.StickyMaxAgeSeconds <= 0 || !cfg.Probe.Enabled {
		return false
	}
	if !s.openAIPriorityStickyCanAge(req) {
		return false
	}
	cache := s.openAIPriorityStickyAgeCache()
	if cache == nil {
		return false
	}
	groupID := int64(0)
	if req.GroupID != nil {
		groupID = *req.GroupID
	}
	ttlSeconds := int(s.openAIWSSessionStickyTTL() / time.Second)
	if ttlSeconds <= 0 {
		ttlSeconds = 3600
	}
	if ttlSeconds < 60 {
		ttlSeconds = 60
	}
	key := openAIPriorityStickyAgeKey(groupID, req.SessionHash)
	ageCtx, cancel := context.WithTimeout(context.WithoutCancel(openAIPriorityContext(ctx)), openAIPrioritySchedulerRedisTimeout)
	defer cancel()
	boundAtMs, err := cache.EnsureOpenAIPrioritySchedulerStickyAge(ageCtx, key, stickyAccount.ID, nowMs, ttlSeconds)
	if err != nil || boundAtMs <= 0 {
		return false
	}
	if nowMs <= boundAtMs {
		return false
	}
	jitterOffsetMs := openAIPriorityStickyJitterOffsetMs(req.SessionHash, groupID, stickyAccount.ID, cfg.StickyJitterSeconds)
	effectiveAgeMs := int64(cfg.StickyMaxAgeSeconds)*1000 - jitterOffsetMs
	if effectiveAgeMs < 0 {
		effectiveAgeMs = 0
	}
	return nowMs-boundAtMs >= effectiveAgeMs
}
