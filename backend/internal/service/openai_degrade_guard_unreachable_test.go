package service

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

type degradeGuardUnreachableCache struct{ config string }

func (c *degradeGuardUnreachableCache) SetTempUnsched(context.Context, int64, *TempUnschedState) error {
	return nil
}
func (c *degradeGuardUnreachableCache) GetTempUnsched(context.Context, int64) (*TempUnschedState, error) {
	return nil, nil
}
func (c *degradeGuardUnreachableCache) DeleteTempUnsched(context.Context, int64) error { return nil }
func (c *degradeGuardUnreachableCache) GetOpenAIDegradeGuardConfig(context.Context) (string, error) {
	return c.config, nil
}

type degradeGuardUnreachableRepo struct {
	AccountRepository
	account     *Account
	available   int
	setCalls    []string
	clearCalls  []string
	setReason   string
	setScope    string
	setUntil    time.Time
	schedulable int
}

func (r *degradeGuardUnreachableRepo) GetByID(context.Context, int64) (*Account, error) {
	return r.account, nil
}

func (r *degradeGuardUnreachableRepo) SetModelRateLimit(_ context.Context, _ int64, key string, until time.Time, reason ...string) error {
	r.setCalls = append(r.setCalls, key)
	r.setScope = key
	r.setReason = strings.Join(reason, " ")
	r.setUntil = until
	return nil
}

func (r *degradeGuardUnreachableRepo) ClearModelRateLimit(_ context.Context, _ int64, key string) error {
	r.clearCalls = append(r.clearCalls, key)
	return nil
}

func (r *degradeGuardUnreachableRepo) CountOpenAITextGuardSchedulableAccounts(context.Context, string) (int, error) {
	return r.available, nil
}

func newDegradeGuardUnreachableService(t *testing.T, cfg map[string]any, available int, held bool) (*RateLimitService, *degradeGuardUnreachableRepo) {
	t.Helper()
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatalf("marshal config: %v", err)
	}
	extra := map[string]any{}
	if held {
		extra[modelRateLimitsKey] = map[string]any{
			openAIDegradeGuardScope("gpt-6.3-astra"): map[string]any{
				"rate_limit_reset_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
				"reason":              openAIDegradeGuardReason,
			},
		}
	}
	repo := &degradeGuardUnreachableRepo{
		account:   &Account{ID: 1123, Platform: PlatformOpenAI, Extra: extra},
		available: available,
	}
	return &RateLimitService{accountRepo: repo, tempUnschedCache: &degradeGuardUnreachableCache{config: string(raw)}}, repo
}

func guardConfig(extra map[string]any) map[string]any {
	cfg := map[string]any{
		"enabled":                          true,
		"dry_run":                          false,
		"api_token":                        "tok",
		"min_available_accounts_per_model": 2,
		"hold_ttl_seconds":                 86400,
	}
	for k, v := range extra {
		cfg[k] = v
	}
	return cfg
}

func TestDegradeGuardUnreachableAppliesHold(t *testing.T) {
	svc, repo := newDegradeGuardUnreachableService(t, guardConfig(nil), 5, false)
	result, err := svc.HandleOpenAIDegradeGuardRequest(context.Background(), OpenAIDegradeGuardRequest{
		Token: "tok", Action: "report_unreachable", AccountID: 1123, Model: "gpt-6.3-astra", Reason: "HTTP 524", Attempts: 3,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.Action != "hold_applied" || result.Available != 5 || result.MinAvailable != 2 {
		t.Fatalf("result = %+v", result)
	}
	if len(repo.setCalls) != 1 || repo.setScope != "openai_degrade_guard:gpt-6.3-astra" {
		t.Fatalf("set calls = %v", repo.setCalls)
	}
	if !strings.HasPrefix(repo.setReason, "openai_degrade_guard:unreachable;attempts=3;last=HTTP 524") {
		t.Fatalf("reason = %q", repo.setReason)
	}
	if repo.setUntil.Before(time.Now().Add(23 * time.Hour)) {
		t.Fatalf("hold ttl too short: %v", repo.setUntil)
	}
}

func TestDegradeGuardUnreachableSanitizesReason(t *testing.T) {
	svc, repo := newDegradeGuardUnreachableService(t, guardConfig(nil), 5, false)
	_, err := svc.HandleOpenAIDegradeGuardRequest(context.Background(), OpenAIDegradeGuardRequest{
		Token: "tok", Action: "report_unreachable", AccountID: 1123, Model: "gpt-6.3-astra",
		Reason: "HTTP 500 <script>alert(1)</script> key=sk-abc", Attempts: 99,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if repo.setReason != "openai_degrade_guard:unreachable;attempts=9;last=error" {
		t.Fatalf("reason not sanitized: %q", repo.setReason)
	}
	for _, keep := range []string{"HTTP 524", "HTTP 500", "timeout", "connection", "non_json"} {
		got := sanitizeOpenAIDegradeGuardUnreachableCode(keep)
		if got != keep {
			t.Fatalf("allowed code %q became %q", keep, got)
		}
	}
	for _, drop := range []string{"HTTP 52x", "HTTP 5240", "sk-abc", "HTTP 500 key=sk-abc", ""} {
		if got := sanitizeOpenAIDegradeGuardUnreachableCode(drop); got != "error" {
			t.Fatalf("code %q must collapse to error, got %q", drop, got)
		}
	}
}

func TestDegradeGuardUnreachableRespectsMinAvailable(t *testing.T) {
	svc, repo := newDegradeGuardUnreachableService(t, guardConfig(nil), 2, false)
	result, err := svc.HandleOpenAIDegradeGuardRequest(context.Background(), OpenAIDegradeGuardRequest{
		Token: "tok", Action: "report_unreachable", AccountID: 1123, Model: "gpt-6.3-astra", Reason: "timeout", Attempts: 3,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.Action != "skipped_min_available" {
		t.Fatalf("action = %q", result.Action)
	}
	if len(repo.setCalls) != 0 {
		t.Fatalf("hold must not be written: %v", repo.setCalls)
	}
}

func TestDegradeGuardUnreachableRefreshesExistingHold(t *testing.T) {
	svc, repo := newDegradeGuardUnreachableService(t, guardConfig(nil), 1, true)
	result, err := svc.HandleOpenAIDegradeGuardRequest(context.Background(), OpenAIDegradeGuardRequest{
		Token: "tok", Action: "report_unreachable", AccountID: 1123, Model: "gpt-6.3-astra", Reason: "connection", Attempts: 3,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.Action != "hold_refreshed" {
		t.Fatalf("action = %q", result.Action)
	}
	if len(repo.setCalls) != 1 {
		t.Fatalf("refresh must write hold: %v", repo.setCalls)
	}
}

func TestDegradeGuardUnreachableDryRunAndAuth(t *testing.T) {
	svc, repo := newDegradeGuardUnreachableService(t, guardConfig(map[string]any{"dry_run": true}), 5, false)
	result, err := svc.HandleOpenAIDegradeGuardRequest(context.Background(), OpenAIDegradeGuardRequest{
		Token: "tok", Action: "report_unreachable", AccountID: 1123, Model: "gpt-6.3-astra", Reason: "HTTP 500", Attempts: 3,
	})
	if err != nil || result.Action != "would_hold" {
		t.Fatalf("dry run result = %+v err = %v", result, err)
	}
	if len(repo.setCalls) != 0 {
		t.Fatalf("dry run must not write: %v", repo.setCalls)
	}
	if _, err := svc.HandleOpenAIDegradeGuardRequest(context.Background(), OpenAIDegradeGuardRequest{
		Token: "bad", Action: "report_unreachable", AccountID: 1123, Model: "gpt-6.3-astra",
	}); err != ErrOpenAIDegradeGuardUnauthorized {
		t.Fatalf("expected unauthorized, got %v", err)
	}
	if _, err := svc.HandleOpenAIDegradeGuardRequest(context.Background(), OpenAIDegradeGuardRequest{
		Token: "tok", Action: "report_unreachable", Model: "gpt-6.3-astra",
	}); err == nil {
		t.Fatal("account_id must be required")
	}
}

func TestDegradeGuardUnreachableReasonDefaults(t *testing.T) {
	reason := openAIDegradeGuardUnreachableReason("", 0)
	if reason != "openai_degrade_guard:unreachable;attempts=1;last=error" {
		t.Fatalf("reason = %q", reason)
	}
}
