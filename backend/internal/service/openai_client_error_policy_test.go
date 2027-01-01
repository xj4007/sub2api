package service

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestOpenAIStandardUpstreamClientErrorUsesFixedGatewayMessages(t *testing.T) {
	cases := []struct {
		name       string
		upstream   int
		wantStatus int
		wantType   string
		wantMsg    string
	}{
		{"unauthorized", http.StatusUnauthorized, http.StatusBadGateway, "upstream_error", "Upstream authentication failed, please contact administrator"},
		{"forbidden", http.StatusForbidden, http.StatusBadGateway, "upstream_error", "Upstream access forbidden, please contact administrator"},
		{"request_too_large", http.StatusRequestEntityTooLarge, http.StatusRequestEntityTooLarge, "invalid_request_error", OpenAIRequestBodyTooLargeClientMessage},
		{"rate_limited", http.StatusTooManyRequests, http.StatusTooManyRequests, "rate_limit_error", "Upstream rate limit exceeded, please retry later"},
		{"overloaded", 529, http.StatusServiceUnavailable, "upstream_error", "Upstream service overloaded, please retry later"},
		{"server_error", http.StatusInternalServerError, http.StatusBadGateway, "upstream_error", "Upstream service temporarily unavailable"},
		{"bad_gateway", http.StatusBadGateway, http.StatusBadGateway, "upstream_error", "Upstream service temporarily unavailable"},
		{"service_unavailable", http.StatusServiceUnavailable, http.StatusBadGateway, "upstream_error", "Upstream service temporarily unavailable"},
		{"gateway_timeout", http.StatusGatewayTimeout, http.StatusBadGateway, "upstream_error", "Upstream service temporarily unavailable"},
		{"unknown", http.StatusUnprocessableEntity, http.StatusBadGateway, "upstream_error", "Upstream request failed"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			status, errType, message := OpenAIStandardUpstreamClientError(tc.upstream)
			require.Equal(t, tc.wantStatus, status)
			require.Equal(t, tc.wantType, errType)
			require.Equal(t, tc.wantMsg, message)
		})
	}
}

func TestOpenAIClientErrorForUpstreamPreservesActionableSemantics(t *testing.T) {
	// Request-scoped diagnostics stay visible after sanitization.
	for _, status := range []int{http.StatusBadRequest, http.StatusNotFound, http.StatusUnprocessableEntity} {
		gotStatus, gotType, gotMsg := OpenAIClientErrorForUpstream(status, "field tools[0].name is invalid", nil)
		require.Equal(t, status, gotStatus)
		require.Equal(t, "field tools[0].name is invalid", gotMsg)
		switch status {
		case http.StatusBadRequest, http.StatusUnprocessableEntity:
			require.Equal(t, "invalid_request_error", gotType)
		case http.StatusNotFound:
			require.Equal(t, "not_found_error", gotType)
		}
	}

	// 413 keeps its own status and fixed wording; it must not become a 5xx.
	gotStatus, gotType, gotMsg := OpenAIClientErrorForUpstream(
		http.StatusRequestEntityTooLarge,
		"request body exceeds this account's proxy limit; secret=must-not-leak",
		nil,
	)
	require.Equal(t, http.StatusRequestEntityTooLarge, gotStatus)
	require.Equal(t, "invalid_request_error", gotType)
	require.Equal(t, OpenAIRequestBodyTooLargeClientMessage, gotMsg)
	require.NotContains(t, gotMsg, "secret")

	// Operational upstream errors never carry upstream text/account details.
	for _, status := range []int{http.StatusUnauthorized, http.StatusPaymentRequired, http.StatusForbidden, http.StatusTooManyRequests, http.StatusInternalServerError} {
		_, _, gotMsg := OpenAIClientErrorForUpstream(status, "upstream account secret@example.test; billing balance", nil)
		require.NotContains(t, gotMsg, "secret@example.test")
		require.NotContains(t, gotMsg, "billing balance")
	}

	// Empty request-scoped bodies still produce a stable gateway message.
	_, _, gotMsg = OpenAIClientErrorForUpstream(http.StatusBadRequest, " ", nil)
	require.Equal(t, openAIUpstreamClientErrorFallbackMessage, gotMsg)
}

func TestOpenAICompatClientErrorType(t *testing.T) {
	cases := map[int]string{
		http.StatusBadRequest:            "invalid_request_error",
		http.StatusRequestEntityTooLarge: "invalid_request_error",
		http.StatusUnprocessableEntity:   "invalid_request_error",
		http.StatusNotFound:              "not_found_error",
		http.StatusTooManyRequests:       "rate_limit_error",
		http.StatusUnauthorized:          "upstream_error",
		http.StatusForbidden:             "upstream_error",
		http.StatusInternalServerError:   "upstream_error",
		http.StatusGone:                  "api_error",
	}
	for status, want := range cases {
		require.Equal(t, want, OpenAICompatClientErrorType(status), "status %d", status)
	}
}

const openAIMinimaxInsufficientQuota400Body = `{"error":{"code":1000007,"message":"商汤小浣熊: 积分余额不足，请充值后重试 [1000007]（这个账号的积分不够这次请求；目录里标为限免（免费）的模型，也可能需要账户里有余额才会放行） (HTTP 400)","type":"insufficient_quota"}}`
const openAIMinimaxInsufficientQuotaMessage = "商汤小浣熊: 积分余额不足，请充值后重试 [1000007]（这个账号的积分不够这次请求；目录里标为限免（免费）的模型，也可能需要账户里有余额才会放行） (HTTP 400)"

func TestOpenAIClientErrorForUpstreamCollapsesOperationalRequestScopedErrors(t *testing.T) {
	cases := []struct {
		name     string
		status   int
		message  string
		body     string
		wantCode int
	}{
		{
			name:     "minimax_insufficient_quota_with_numeric_provider_code",
			status:   http.StatusBadRequest,
			message:  openAIMinimaxInsufficientQuotaMessage,
			body:     openAIMinimaxInsufficientQuota400Body,
			wantCode: http.StatusBadGateway,
		},
		{
			name:     "insufficient_quota_with_invalid_request_type",
			status:   http.StatusBadRequest,
			message:  "You exceeded your current quota",
			body:     `{"error":{"type":"invalid_request_error","code":"insufficient_quota","message":"You exceeded your current quota"}}`,
			wantCode: http.StatusBadGateway,
		},
		{
			name:     "localized_balance_message_only",
			status:   http.StatusBadRequest,
			message:  "积分余额不足，请充值后重试",
			body:     `{"error":{"type":"invalid_request_error","code":1000007,"message":"积分余额不足，请充值后重试"}}`,
			wantCode: http.StatusBadGateway,
		},
		{
			name:     "operational_404_account_state",
			status:   http.StatusNotFound,
			message:  "This account has been disabled",
			body:     `{"error":{"code":"account_disabled","message":"This account has been disabled"}}`,
			wantCode: http.StatusBadGateway,
		},
		{
			name:     "regular_validation_diagnostic",
			status:   http.StatusBadRequest,
			message:  "temperature must be between 0 and 2",
			body:     `{"error":{"type":"invalid_request_error","code":"invalid_parameter","param":"temperature","message":"temperature must be between 0 and 2"}}`,
			wantCode: http.StatusBadRequest,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotStatus, gotType, gotMsg := OpenAIClientErrorForUpstream(tc.status, tc.message, []byte(tc.body))
			require.Equal(t, tc.wantCode, gotStatus)
			if tc.wantCode == http.StatusBadGateway {
				require.Equal(t, "upstream_error", gotType)
				require.Equal(t, "Upstream request failed", gotMsg)
				for _, leak := range []string{"商汤小浣熊", "积分", "余额", "充值", "insufficient_quota", "1000007", "quota"} {
					require.NotContains(t, gotMsg, leak)
				}
			} else {
				require.Equal(t, tc.status, gotStatus)
				require.Equal(t, "invalid_request_error", gotType)
				require.Equal(t, tc.message, gotMsg)
			}
		})
	}
}
