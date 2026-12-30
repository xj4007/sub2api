package service

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"time"
)

const (
	smartMinute        = int64(time.Minute / time.Millisecond)
	smartSessionWindow = 15 * smartMinute
	smartChannelWindow = 10 * smartMinute
	smartEvidenceAge   = 5 * smartMinute
	smartStateTTL      = 30 * time.Minute
)

// S, L and XL: total input tokens, including cache reads/writes. Only the
// scheduling prediction uses bytes. Never count an estimate as an actual slow turn.
func smartBucket(tokens int) int {
	switch {
	case tokens >= 200000:
		return 2
	case tokens >= 50000:
		return 1
	default:
		return 0
	}
}
func smartLimit(bucket int) int {
	if bucket == 0 {
		return 20000
	}
	return 50000
}

type smartSample struct {
	ID      string `json:"id"`
	At      int64  `json:"at"`
	Start   int64  `json:"start"`
	MS      int    `json:"ms"`
	User    string `json:"u,omitempty"`
	Session string `json:"s,omitempty"`
	Slow    bool   `json:"slow,omitempty"`
	High    bool   `json:"high,omitempty"`
	Failure bool   `json:"failure,omitempty"`
}

type smartWindow []smartSample

func (w *smartWindow) add(x smartSample, age int64, limit int) bool {
	for _, p := range *w {
		if p.ID == x.ID {
			return false
		}
	}
	// An earlier completion can be written last on another instance.
	v := *w
	pos := len(v)
	for pos > 0 && v[pos-1].At > x.At {
		pos--
	}
	v = slices.Insert(v, pos, x)
	cutoff := v[len(v)-1].At - age
	for len(v) > limit || v[0].At < cutoff {
		v = v[1:]
	}
	*w = v
	return v[len(v)-1].At-x.At <= age
}

type smartEvidence struct {
	slow, severe, users, sessions int
	high                          int
	repeated, sequentialSevere    bool
}

func (w smartWindow) evidence() smartEvidence {
	var d smartEvidence
	users, sessions := make(map[string]struct{}), make(map[string]struct{})
	var first, latest, firstSevere, latestSevere int64
	for _, z := range w {
		if !z.Slow {
			continue
		}
		d.slow++
		if z.High {
			d.high++
		}
		if z.User != "" {
			users[z.User] = struct{}{}
		}
		if z.Session != "" {
			sessions[z.Session] = struct{}{}
		}
		at := z.Start + int64(z.MS)
		if first == 0 || at < first {
			first = at
		}
		if z.Start > latest {
			latest = z.Start
		}
		if z.MS > 60000 {
			d.severe++
			if firstSevere == 0 || at < firstSevere {
				firstSevere = at
			}
			if z.Start > latestSevere {
				latestSevere = z.Start
			}
		}
	}
	d.users, d.sessions = len(users), len(sessions)
	// A burst of concurrent requests can be one outage, not repeated failures.
	d.repeated = d.slow >= 3 && latest >= first
	d.sequentialSevere = d.severe >= 2 && latestSevere >= firstSevere
	return d
}

type smartSessionState struct {
	Route      string      `json:"route"`
	Window     smartWindow `json:"w,omitempty"`
	Tokens     int         `json:"tokens"`
	Bytes      int         `json:"bytes"`
	Last       int64       `json:"last"`
	Avoid      string      `json:"avoid,omitempty"`
	Until      int64       `json:"until,omitempty"`
	Preferred  string      `json:"preferred,omitempty"`
	BoundUntil int64       `json:"bound_until,omitempty"`
}

func (st *smartSessionState) observe(route string, t *smartTTFTRequest, tokens int, x smartSample) bool {
	if x.At < st.Last && st.Route != route {
		return false
	}
	// A hard upstream failure (524/timeout/5xx) is immediate, short-lived
	// session evidence. It prevents the next "continue" request from selecting
	// the same failed route without turning one transient failure into a
	// cluster-wide pause.
	if x.Failure {
		if x.At < st.Last {
			return false
		}
		st.Route = route
		st.Window = nil
		st.Avoid = route
		st.Until = x.At + 5*smartMinute
		st.Preferred, st.BoundUntil = "", 0
		st.Last, st.Tokens, st.Bytes = x.At, tokens, t.bodyBytes
		return true
	}
	if st.Until > x.At && st.Avoid == route {
		return false
	}
	if st.Route != route {
		st.Window = nil
		st.Route = route
	}
	if x.At >= st.Last {
		st.Last, st.Tokens, st.Bytes = x.At, tokens, t.bodyBytes
	}
	// A successful migration gets a tenant-local binding, NOT the old shared sticky key.
	// A late in-flight completion must never undo a newer escape.
	if st.Until > x.At && st.Avoid != "" && route != st.Avoid && !x.Slow && !t.weak && x.Start >= st.Until-smartSessionWindow && st.Preferred == "" {
		st.Preferred = route
		st.BoundUntil = x.At + 30*smartMinute
	}
	x.User = ""
	x.Session = ""
	if !st.Window.add(x, smartSessionWindow, 5) || !x.Slow || st.Until > x.At {
		return false
	}
	d := st.Window.evidence()
	if !d.repeated && !d.sequentialSevere {
		return false
	}
	st.Avoid, st.Until = route, x.At+smartSessionWindow
	if t.weak {
		st.Until = x.At + 5*smartMinute
	}
	st.Preferred, st.BoundUntil = "", 0
	st.Window = nil
	return true
}

// This compact snapshot is all the scheduler reads for each candidate. The
// bounded raw windows stay off the hot path. Times are absolute Unix milliseconds.
type smartBand struct {
	HealthyUntil int64 `json:"healthy,omitempty"`
	ReviewUntil  int64 `json:"review,omitempty"`
	PauseUntil   int64 `json:"pause,omitempty"`
}
type smartHealth struct {
	Bands  [3]smartBand `json:"bands"`
	LastAt int64        `json:"last,omitempty"`
}

func (h smartHealth) paused(bin int, now int64) bool {
	n := 0
	for i, b := range h.Bands {
		if b.PauseUntil > now {
			if i == bin {
				return true
			}
			n++
		}
	}
	return n >= 2
}
func (b *smartBand) observe(w smartWindow) (smartEvidence, bool) {
	d := w.evidence()
	last := w[len(w)-1]
	b.HealthyUntil = 0
	if !last.Slow && len(w) >= 2 {
		fast := 0
		for _, a := range w[max(0, len(w)-3):] {
			if !a.Slow && last.At-a.At <= smartEvidenceAge {
				fast++
			}
		}
		if fast >= 2 {
			b.HealthyUntil = last.At + smartEvidenceAge
		}
	}
	if !last.Slow {
		return d, false
	}
	if last.MS > 60000 || d.repeated {
		b.ReviewUntil = last.At + smartEvidenceAge
	}
	if b.PauseUntil > last.At || !d.repeated || d.users < 2 || d.slow*5 < len(w) || d.high == d.slow {
		return d, false
	}
	// A pause is only a proposal. The selection path additionally requires a
	// healthy alternative and a capacity floor in THIS group and length band.
	b.PauseUntil = last.At + smartChannelWindow
	return d, true
}

func smartDecode(raw string, out any) error {
	if raw == "" {
		return nil
	}
	if len(raw) > 64<<10 || json.Unmarshal([]byte(raw), out) != nil {
		return errors.New("invalid smart TTFT state")
	}
	return nil
}
func smartJSON(v any) string { b, _ := json.Marshal(v); return string(b) }

func (t *smartTTFTRequest) record(ctx context.Context, cache smartTTFTCache, route string, accountID int64, tokens int, x smartSample) error {
	if cache == nil {
		return errors.New("smart TTFT cache unavailable")
	}
	bin := smartBucket(tokens)
	x.Slow = x.Failure || x.MS > smartLimit(bin)
	winKey := t.scope + "w:" + route + ":" + string(rune('0'+bin))
	healthKey := t.scope + "h:" + route
	sk := t.sessionKey()
	keys := []string{winKey, healthKey}
	if sk != "" {
		keys = append(keys, sk)
	}
	var sessionHit, channelHit bool
	var d smartEvidence
	err := cache.UpdateSmartTTFT(ctx, keys, func(values map[string]string) (map[string]string, error) {
		sessionHit, channelHit = false, false
		var w smartWindow
		var h smartHealth
		var st smartSessionState
		for k, v := range map[string]any{winKey: &w, healthKey: &h, sk: &st} {
			if err := smartDecode(values[k], v); err != nil {
				return nil, err
			}
		}
		if !w.add(x, smartChannelWindow, 32) {
			return nil, nil
		}
		if x.At > h.LastAt {
			h.LastAt = x.At
		}
		d, channelHit = h.Bands[bin].observe(w)
		updates := map[string]string{winKey: smartJSON(w), healthKey: smartJSON(h)}
		if sk != "" {
			sessionHit = st.observe(route, t, tokens, x)
			updates[sk] = smartJSON(st)
		}
		return updates, nil
	}, smartStateTTL)
	if err == nil && (sessionHit || channelHit) {
		slog.Info("smart_ttft_signal", "group_id", t.group, "account_id", accountID, "model", t.model, "bucket", bin, "session_avoid", sessionHit, "channel_review", channelHit, "weak", t.weak, "slow", d.slow, "users", d.users, "sessions", d.sessions, "failure", x.Failure, "dry_run", t.cfg.DryRun)
	}
	return err
}
