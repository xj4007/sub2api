package service

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestModelIntegrityCandyGuardScopeMakesDeepseekModelUnschedulable(t *testing.T) {
	scope := modelIntegrityCandyGuardScope(" deepseek-flash ")
	if scope != "model_integrity_candy_guard:deepseek-flash" {
		t.Fatalf("scope = %q", scope)
	}
	account := &Account{
		ID:          1001,
		Platform:    PlatformDeepseek,
		Status:      StatusActive,
		Schedulable: true,
		Extra: map[string]any{
			modelRateLimitsKey: map[string]any{
				scope: map[string]any{
					"rate_limit_reset_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
					"reason":              modelIntegrityCandyGuardReason + ":answer!=21",
				},
			},
		},
	}
	if account.IsSchedulableForModelWithContext(context.Background(), "deepseek-flash") {
		t.Fatal("candy guard scope should make deepseek-flash unschedulable")
	}
	if !account.IsSchedulableForModelWithContext(context.Background(), "deepseek-v4-pro") {
		t.Fatal("candy guard must not block other models")
	}
	if got := normalizeModelRateLimitDiagnosticReason(modelIntegrityCandyGuardReason + ":answer!=21"); got != modelIntegrityCandyGuardReason {
		t.Fatalf("diagnostic reason = %q", got)
	}
}

func TestModelIntegrityCandyGuardHoldAndRelease(t *testing.T) {
	svc, repo := newDegradeGuardUnreachableService(t, guardConfig(nil), 0, false)
	req := OpenAIDegradeGuardRequest{Token: "tok", Action: "report_candy", AccountID: 1123, Model: "deepseek-flash", Verdict: "fail"}

	result, err := svc.HandleOpenAIDegradeGuardRequest(context.Background(), req)
	if err != nil {
		t.Fatalf("hold: %v", err)
	}
	if result.Action != "hold_applied" {
		t.Fatalf("action = %q", result.Action)
	}
	if repo.setScope != "model_integrity_candy_guard:deepseek-flash" {
		t.Fatalf("scope = %q", repo.setScope)
	}
	if !strings.Contains(repo.setReason, "answer!=21") {
		t.Fatalf("reason = %q", repo.setReason)
	}
	if repo.setUntil.Before(time.Now().Add(23 * time.Hour)) {
		t.Fatalf("hold ttl too short: %v", repo.setUntil)
	}

	// 已停调时再报 fail → 刷新。
	resetAt := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	repo.account.Extra = map[string]any{
		modelRateLimitsKey: map[string]any{
			"model_integrity_candy_guard:deepseek-flash": map[string]any{
				"rate_limit_reset_at": resetAt,
				"reason":              modelIntegrityCandyGuardReason,
			},
		},
	}
	result, err = svc.HandleOpenAIDegradeGuardRequest(context.Background(), req)
	if err != nil {
		t.Fatalf("refresh: %v", err)
	}
	if result.Action != "hold_refreshed" {
		t.Fatalf("refresh action = %q", result.Action)
	}

	// 复检答 21 → 解除。
	req.Verdict = "pass"
	result, err = svc.HandleOpenAIDegradeGuardRequest(context.Background(), req)
	if err != nil {
		t.Fatalf("release: %v", err)
	}
	if result.Action != "released" {
		t.Fatalf("release action = %q", result.Action)
	}
	if len(repo.clearCalls) != 1 || repo.clearCalls[0] != "model_integrity_candy_guard:deepseek-flash" {
		t.Fatalf("clear calls = %v", repo.clearCalls)
	}
}

func TestModelIntegrityCandyGuardDryRunAndNoMinAvailable(t *testing.T) {
	svc, repo := newDegradeGuardUnreachableService(t, guardConfig(map[string]any{"dry_run": true}), 0, false)
	result, err := svc.HandleOpenAIDegradeGuardRequest(context.Background(), OpenAIDegradeGuardRequest{
		Token: "tok", Action: "report_candy", AccountID: 1123, Model: "deepseek-flash", Verdict: "fail",
	})
	if err != nil {
		t.Fatalf("dry run: %v", err)
	}
	if result.Action != "would_hold" || len(repo.setCalls) != 0 {
		t.Fatalf("dry run action=%q setCalls=%v", result.Action, repo.setCalls)
	}
	// 该守卫不套用最低可用账号保护：available=0 也照样 hold。
	if result.MinAvailable != 0 || result.Available != 0 {
		t.Fatalf("unexpected availability fields: %+v", result)
	}
	// 未停调时 pass 是 noop。
	result, err = svc.HandleOpenAIDegradeGuardRequest(context.Background(), OpenAIDegradeGuardRequest{
		Token: "tok", Action: "report_candy", AccountID: 1123, Model: "deepseek-flash", Verdict: "pass",
	})
	if err != nil || result.Action != "noop" {
		t.Fatalf("noop: %+v %v", result, err)
	}
	// 非法 verdict 报错。
	if _, err := svc.HandleOpenAIDegradeGuardRequest(context.Background(), OpenAIDegradeGuardRequest{
		Token: "tok", Action: "report_candy", AccountID: 1123, Model: "deepseek-flash", Verdict: "wat",
	}); err == nil {
		t.Fatal("expected error for unknown verdict")
	}
}

func TestModelIntegrityCandyGuardScopeMakesOpenAIModelUnschedulable(t *testing.T) {
	scope := modelIntegrityCandyGuardScope("gpt-6.3-astra")
	account := &Account{
		ID:          1123,
		Platform:    PlatformOpenAI,
		Status:      StatusActive,
		Schedulable: true,
		Extra: map[string]any{
			modelRateLimitsKey: map[string]any{
				scope: map[string]any{
					"rate_limit_reset_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
					"reason":              modelIntegrityCandyGuardReason + ":answer!=21",
				},
			},
		},
	}
	if account.IsSchedulableForModelWithContext(context.Background(), "gpt-6.3-astra") {
		t.Fatal("#5 candy guard scope should make gpt-6.3-astra unschedulable")
	}
	if !account.IsSchedulableForModelWithContext(context.Background(), "gpt-6.2-sol") {
		t.Fatal("#5 candy guard must not block other models")
	}
}
