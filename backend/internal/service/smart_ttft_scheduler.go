package service

import (
	"context"
	"strings"
	"time"
)

// applySmartTTFTSelection applies only soft, reversible routing preferences.
// It is invoked before strict-priority tiering. If the state read fails, or if
// every candidate would be excluded, the original candidate set is preserved.
// Hard pins (previous response / file owner) never reach this path because
// WithSmartTTFT does not attach a smart context to those requests.
func (s *OpenAIGatewayService) applySmartTTFTSelection(
	ctx context.Context,
	req *OpenAIAccountScheduleRequest,
	candidates []*Account,
) []*Account {
	if s == nil || req == nil || len(candidates) == 0 {
		return candidates
	}
	t := smartRequest(ctx)
	if t == nil || t.cfg.DryRun {
		return candidates
	}
	cache := s.smartCache()
	if cache == nil {
		return candidates
	}
	now := time.Now().UnixMilli()
	routes := make(map[int64]string, len(candidates))
	keys := make([]string, 0, len(candidates)+1)
	for _, a := range candidates {
		if a == nil {
			continue
		}
		route, _ := t.route(a, req.RequestedModel)
		if route == "" {
			continue
		}
		routes[a.ID] = route
		keys = append(keys, t.scope+"h:"+route)
	}
	sessionKey := t.sessionKey()
	if sessionKey != "" {
		keys = append(keys, sessionKey)
	}
	if len(keys) == 0 {
		return candidates
	}
	readCtx, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	values, err := cache.ReadSmartTTFT(readCtx, keys)
	cancel()
	if err != nil {
		s.smartTTFT.warn("selection_read")
		return candidates
	}

	var session smartSessionState
	if sessionKey != "" {
		if err := smartDecode(values[sessionKey], &session); err != nil {
			return candidates
		}
	}
	preferred := ""
	if session.Preferred != "" && session.BoundUntil > now {
		preferred = session.Preferred
	}
	sessionAvoid := make(map[string]struct{})
	channelAvoid := make(map[string]struct{})
	healthy := make(map[string]bool)
	for _, a := range candidates {
		route := routes[a.ID]
		if route == "" {
			continue
		}
		if session.Until > now && session.Avoid == route {
			sessionAvoid[route] = struct{}{}
		}
		var h smartHealth
		if err := smartDecode(values[t.scope+"h:"+route], &h); err == nil {
			healthy[route] = h.Bands[t.bucket].HealthyUntil > now
			if t.cfg.Channel && h.paused(t.bucket, now) {
				channelAvoid[route] = struct{}{}
			}
		}
	}
	if len(sessionAvoid) == 0 && len(channelAvoid) == 0 {
		if preferred != "" {
			for _, a := range candidates {
				if routes[a.ID] == preferred {
					req.StickyAccountID = a.ID
					break
				}
			}
		}
		return candidates
	}

	// Session avoidance is per-tenant and may move the only alternative. Channel
	// pause is broader, so keep a floor of two usable candidates when possible.
	filtered := make([]*Account, 0, len(candidates))
	for _, a := range candidates {
		if _, blocked := sessionAvoid[routes[a.ID]]; !blocked {
			filtered = append(filtered, a)
		}
	}
	if len(filtered) == 0 {
		return candidates
	}
	if len(channelAvoid) > 0 && len(filtered) > 2 {
		withCapacity := make([]*Account, 0, len(filtered))
		for _, a := range filtered {
			if _, blocked := channelAvoid[routes[a.ID]]; !blocked {
				withCapacity = append(withCapacity, a)
			}
		}
		if len(withCapacity) > 0 && len(withCapacity) >= 2 {
			filtered = withCapacity
		}
	}
	if len(filtered) == len(candidates) {
		return candidates
	}
	if req.StickyAccountID > 0 {
		if _, blocked := sessionAvoid[routes[req.StickyAccountID]]; blocked {
			req.StickyAccountID = 0
		} else if _, blocked := channelAvoid[routes[req.StickyAccountID]]; blocked {
			// If channel pause was not applied due to the floor, this route is
			// still present in filtered and the sticky binding stays valid.
			stillThere := false
			for _, a := range filtered {
				if a.ID == req.StickyAccountID {
					stillThere = true
					break
				}
			}
			if !stillThere {
				req.StickyAccountID = 0
			}
		}
	}
	if preferred != "" {
		for _, a := range filtered {
			if routes[a.ID] == preferred {
				req.StickyAccountID = a.ID
				break
			}
		}
	}
	if req.StickyAccountID == 0 {
		// After an avoidance event, prefer a route with fresh fast evidence
		// (including a successful probe) rather than an arbitrary candidate.
		for _, a := range filtered {
			if healthy[routes[a.ID]] {
				req.StickyAccountID = a.ID
				break
			}
		}
	}
	return filtered
}

// isOfficialDeepseekAccount is intentionally conservative. Missing adaptive
// protocol bases fall back to the official provider default, so any such
// account makes a mixed group skip DeepSeek strict tiering altogether.
func isOfficialDeepseekAccount(a *Account) bool {
	if a == nil || a.Platform != PlatformDeepseek {
		return false
	}
	if a.IsAdaptiveAPIProtocol() {
		for _, protocol := range []string{APIProtocolChatCompletions, APIProtocolResponses, APIProtocolAnthropic} {
			base := strings.TrimSpace(a.GetCNProtocolBaseURL(protocol))
			if base == "" || isDeepseekOfficialHost(base) {
				return true
			}
		}
		return false
	}
	base := strings.TrimSpace(a.GetCredential("base_url"))
	return base == "" || isDeepseekOfficialHost(base)
}

func (s *OpenAIGatewayService) filterSmartDeepseekStrictPriorityTier(
	ctx context.Context,
	req OpenAIAccountScheduleRequest,
	accounts []*Account,
) ([]*Account, bool) {
	if len(accounts) == 0 {
		return nil, false
	}
	// Official DeepSeek accounts are exempt from this new strategy. In a mixed
	// group, do not change tier ordering for either kind of account.
	for _, a := range accounts {
		if isOfficialDeepseekAccount(a) {
			return accounts, false
		}
	}
	eligible := make([]*Account, 0, len(accounts))
	var sticky *Account
	for _, a := range accounts {
		if a == nil || a.Platform != PlatformDeepseek || !a.IsOpenAICompatible() ||
			!a.IsSchedulableForModelWithContext(ctx, req.RequestedModel) {
			continue
		}
		eligible = append(eligible, a)
		if req.StickyAccountID > 0 && a.ID == req.StickyAccountID {
			sticky = a
		}
	}
	if len(eligible) == 0 {
		return accounts, false
	}
	if req.StickyWeighted && sticky != nil {
		// Preserve an existing healthy session binding; new sessions still
		// choose the highest-priority tier.
		return []*Account{sticky}, false
	}
	best := openAIAccountSchedulingPriority(eligible[0])
	for _, a := range eligible[1:] {
		if p := openAIAccountSchedulingPriority(a); p < best {
			best = p
		}
	}
	top := make([]*Account, 0, len(eligible))
	for _, a := range eligible {
		if openAIAccountSchedulingPriority(a) == best {
			top = append(top, a)
		}
	}
	if len(top) == 0 {
		return accounts, false
	}
	return top, false
}
