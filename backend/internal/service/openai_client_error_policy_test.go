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
		gotStatus, gotType, gotMsg := OpenAIClientErrorForUpstream(status, "field tools[0].name is invalid")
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
	)
	require.Equal(t, http.StatusRequestEntityTooLarge, gotStatus)
	require.Equal(t, "invalid_request_error", gotType)
	require.Equal(t, OpenAIRequestBodyTooLargeClientMessage, gotMsg)
	require.NotContains(t, gotMsg, "secret")

	// Operational upstream errors never carry upstream text/account details.
	for _, status := range []int{http.StatusUnauthorized, http.StatusPaymentRequired, http.StatusForbidden, http.StatusTooManyRequests, http.StatusInternalServerError} {
		_, _, gotMsg := OpenAIClientErrorForUpstream(status, "upstream account secret@example.test; billing balance")
		require.NotContains(t, gotMsg, "secret@example.test")
		require.NotContains(t, gotMsg, "billing balance")
	}

	// Empty request-scoped bodies still produce a stable gateway message.
	_, _, gotMsg = OpenAIClientErrorForUpstream(http.StatusBadRequest, " ")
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
