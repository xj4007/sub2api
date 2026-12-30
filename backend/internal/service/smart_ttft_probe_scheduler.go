package service

import (
	"context"
	"log/slog"
	"time"
)

// Optional background probe. It is deliberately best-effort and never runs in
// request context: a slow/failed probe must not delay a user request or create
// a slow sample, and the probe itself never changes account availability.
const (
	smartProbeInterval = 5 * time.Minute
	smartProbeTimeout  = 15 * time.Second
)

type smartProbeState struct {
	Day      string `json:"day,omitempty"`
	Count    int    `json:"count,omitempty"`
	LastAt   int64  `json:"last_at,omitempty"`
	LastOK   bool   `json:"last_ok,omitempty"`
	LastTTFT int    `json:"last_ttft_ms,omitempty"`
}

func (s *OpenAIGatewayService) scheduleSmartTTFTProbe(t *smartTTFTRequest, accountID int64, model, route, protocol string) {
	if s == nil || t == nil || !t.cfg.Probe || t.cfg.DryRun || route == "" || accountID <= 0 || model == "" {
		return
	}
	if s.accountRepo == nil || s.httpUpstream == nil || s.rateLimitService == nil {
		return
	}
	key := t.scope + "p:" + route
	nowMs := time.Now().UnixMilli()
	s.smartTTFT.probeMu.Lock()
	if s.smartTTFT.probeNext == nil {
		s.smartTTFT.probeNext = map[string]int64{}
	}
	if s.smartTTFT.probeNext[key] > nowMs {
		s.smartTTFT.probeMu.Unlock()
		return
	}
	s.smartTTFT.probeNext[key] = nowMs + smartProbeInterval.Milliseconds()
	if len(s.smartTTFT.probeNext) > 2048 {
		s.smartTTFT.probeNext = map[string]int64{key: nowMs + smartProbeInterval.Milliseconds()}
	}
	s.smartTTFT.probeMu.Unlock()
	go func() {
		claimCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		cache := s.smartCache()
		if cache == nil {
			return
		}
		now := time.Now()
		claimed := false
		var state smartProbeState
		err := cache.UpdateSmartTTFT(claimCtx, []string{key}, func(values map[string]string) (map[string]string, error) {
			// UpdateSmartTTFT may retry the callback after a CAS conflict. Keep
			// the decoded state local so a retry cannot increment stale counters.
			claimed = false
			var current smartProbeState
			if err := smartDecode(values[key], &current); err != nil {
				return nil, err
			}
			day := now.Format("20060102")
			if current.Day != day {
				current.Day, current.Count = day, 0
			}
			if current.Count >= t.cfg.ProbeDailyLimit {
				return nil, nil
			}
			if now.UnixMilli()-current.LastAt < smartProbeInterval.Milliseconds() {
				return nil, nil
			}
			current.Count++
			current.LastAt = now.UnixMilli()
			state = current
			claimed = true
			return map[string]string{key: smartJSON(current)}, nil
		}, 24*time.Hour)
		if err != nil || !claimed {
			if err != nil {
				s.smartTTFT.warn("probe_claim")
			}
			return
		}

		account, err := s.accountRepo.GetByID(claimCtx, accountID)
		if err != nil || account == nil || account.Type != AccountTypeAPIKey {
			return
		}
		// Revalidate after loading the mutable account row: a base URL/protocol
		// change between selection and this goroutine must not probe the new URL.
		if currentRoute, currentProtocol := t.route(account, model); currentRoute != route || currentProtocol != protocol {
			return
		}
		if !account.IsSchedulableForModelWithContext(claimCtx, model) {
			return
		}
		probeCtx, probeCancel := context.WithTimeout(context.Background(), smartProbeTimeout)
		defer probeCancel()
		ttft, probeErr := s.executeSmartTTFTProbe(probeCtx, account, model, protocol)
		now = time.Now()
		state.LastOK = probeErr == nil
		state.LastTTFT = ttft
		// Do not write a failed/slow probe into the user slow-sample window.
		// The optional probe is an observability signal until enough data exists.
		updateCtx, updateCancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer updateCancel()
		healthKey := t.scope + "h:" + route
		_ = cache.UpdateSmartTTFT(updateCtx, []string{key, healthKey}, func(values map[string]string) (map[string]string, error) {
			var current smartProbeState
			if err := smartDecode(values[key], &current); err != nil {
				return nil, err
			}
			if current.Day != now.Format("20060102") {
				current.Day, current.Count = now.Format("20060102"), 0
			}
			current.LastOK, current.LastTTFT = state.LastOK, state.LastTTFT
			updates := map[string]string{key: smartJSON(current)}
			if state.LastOK && ttft > 0 && ttft <= 15000 {
				var health smartHealth
				if err := smartDecode(values[healthKey], &health); err != nil {
					return nil, err
				}
				// A tiny short prompt is health evidence for the short bucket only;
				// it must not erase a pause or claim proof for long contexts.
				health.Bands[0].HealthyUntil = now.UnixMilli() + smartEvidenceAge
				updates[healthKey] = smartJSON(health)
			}
			return updates, nil
		}, 24*time.Hour)
		slog.Info("smart_ttft_probe", "group_id", t.group, "account_id", accountID, "model", model, "ok", state.LastOK, "ttft_ms", ttft)
	}()
}
