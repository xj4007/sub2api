package service

import (
	"context"
	"testing"
	"time"
)

func TestOpenAIDegradeGuardScopeIsIsolatedFromTextGuardScope(t *testing.T) {
	scope := openAIDegradeGuardScope(" GPT-6.3-Astra ")
	if scope != "openai_degrade_guard:gpt-6.3-astra" {
		t.Fatalf("unexpected scope: %q", scope)
	}
	account := &Account{
		Platform: PlatformOpenAI,
		Extra: map[string]any{
			modelRateLimitsKey: map[string]any{
				scope: map[string]any{
					"rate_limit_reset_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
					"reason":              openAIDegradeGuardReason,
				},
			},
		},
	}
	if !account.isModelRateLimitedWithContext(context.Background(), "gpt-6.3-astra") {
		t.Fatal("expected degrade guard scope to make model unschedulable")
	}
	if account.isRateLimitActiveForKey("gpt-6.3-astra") {
		t.Fatal("degrade guard must not write the base model rate-limit scope")
	}
}

func TestOpenAIDegradeGuardReasonDiagnosticNormalizes(t *testing.T) {
	reason := openAIDegradeGuardReasonWithEvidence("gpt-6-luna", 0.999)
	if got := normalizeModelRateLimitDiagnosticReason(reason); got != openAIDegradeGuardReason {
		t.Fatalf("normalize reason = %q, want %q (raw %q)", got, openAIDegradeGuardReason, reason)
	}
}

func TestOpenAIDegradeGuardConfigNormalize(t *testing.T) {
	cfg := normalizeOpenAIDegradeGuardConfig(openAIDegradeGuardConfig{})
	if cfg.MinAvailableAccountsPerModel != defaultOpenAIDegradeGuardMinAvailable {
		t.Fatalf("min available = %d", cfg.MinAvailableAccountsPerModel)
	}
	if cfg.HoldTTLSeconds != defaultOpenAIDegradeGuardHoldTTLSeconds {
		t.Fatalf("hold ttl = %d", cfg.HoldTTLSeconds)
	}
}
