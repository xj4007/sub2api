//go:build unit

package service

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestSanitizeOpenAIResponseFailedEventStripsSafetyReviewDetails(t *testing.T) {
	payload := []byte(`{"type":"response.failed","sequence_number":3,"response":{"id":"resp_1","status":"failed","error":{"type":"invalid_request_error","code":"misalignment_policy_violation","message":"This request was blocked by our safety systems.","misalignment":{"detailed_explanation":"another user's private project summary","steer":{"message":"another user's private instruction"}}}}}`)

	out, changed := sanitizeOpenAIResponseFailedEventForClient(payload, "response.failed", false)
	require.True(t, changed)
	require.False(t, gjson.GetBytes(out, "response.error.misalignment").Exists())
	require.Equal(t, "misalignment_policy_violation", gjson.GetBytes(out, "response.error.code").String())
	require.Equal(t, "This request was blocked by our safety systems.", gjson.GetBytes(out, "response.error.message").String())
	require.NotContains(t, string(out), "another user's private")
}

func TestSanitizeOpenAIErrorEventStripsSafetyReviewDetails(t *testing.T) {
	payload := []byte(`{"type":"error","sequence_number":3,"error":{"type":"invalid_request_error","code":"misalignment_policy_violation","message":"This request was blocked by our safety systems.","misalignment":{"detailed_explanation":"another user's private project summary"}}}`)

	out, changed := sanitizeOpenAIResponseFailedEventForClient(payload, "error", false)
	require.True(t, changed)
	require.False(t, gjson.GetBytes(out, "error.misalignment").Exists())
	require.Equal(t, "misalignment_policy_violation", gjson.GetBytes(out, "error.code").String())
	require.Equal(t, "This request was blocked by our safety systems.", gjson.GetBytes(out, "error.message").String())
	require.NotContains(t, string(out), "another user's private")
}

func TestSanitizeOpenAIFailedEventWithoutReviewDetailsIsUnchanged(t *testing.T) {
	payload := []byte(`{"type":"response.failed","response":{"status":"failed","error":{"type":"server_error","code":"upstream_error","message":"Upstream response failed"}}}`)

	out, changed := sanitizeOpenAIResponseFailedEventForClient(payload, "response.failed", false)
	require.False(t, changed)
	require.JSONEq(t, string(payload), string(out))
}

const misalignmentFailedFrame = `{"type":"response.failed","sequence_number":3,"response":{"id":"resp_1","status":"failed","error":{"type":"invalid_request_error","code":"misalignment_policy_violation","message":"blocked","misalignment":{"detailed_explanation":"another user's private project summary"}}}}`
const misalignmentErrorFrame = `{"type":"error","error":{"type":"invalid_request_error","code":"misalignment_policy_violation","message":"blocked","misalignment":{"detailed_explanation":"another user's private project summary"}}}`

func TestStripOpenAISafetyReviewDetailsForClient(t *testing.T) {
	for _, tt := range []struct{ name, in, codePath string }{
		{"response_failed", misalignmentFailedFrame, "response.error.code"},
		{"error", misalignmentErrorFrame, "error.code"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			out, ok := stripOpenAISafetyReviewDetailsForClient([]byte(tt.in))
			require.True(t, ok)
			require.NotContains(t, string(out), "misalignment\":")
			require.NotContains(t, string(out), "private project summary")
			require.Equal(t, "misalignment_policy_violation", gjson.GetBytes(out, tt.codePath).String())
			require.Equal(t, "blocked", gjson.GetBytes(out, strings.Replace(tt.codePath, "code", "message", 1)).String())
		})
	}

	// Frames without the field, or of other event types, stay byte-identical.
	for _, in := range []string{
		`{"type":"response.failed","response":{"status":"failed","error":{"code":"x","message":"m"}}}`,
		`{"type":"response.output_text.delta","delta":"misalignment","error":{"misalignment":{"a":1}}}`,
		`not json misalignment`,
	} {
		out, ok := stripOpenAISafetyReviewDetailsForClient([]byte(in))
		require.True(t, ok)
		require.Equal(t, in, string(out))
	}
}

func TestStripOpenAISafetyReviewDetailsFromFailedResponseForClient(t *testing.T) {
	failed := `{"id":"resp_1","status":"failed","error":{"code":"c","message":"m","misalignment":{"x":1}}}`
	out := stripOpenAISafetyReviewDetailsFromFailedResponseForClient([]byte(failed))
	require.False(t, gjson.GetBytes(out, "error.misalignment").Exists())
	require.Equal(t, "c", gjson.GetBytes(out, "error.code").String())
	require.Equal(t, "m", gjson.GetBytes(out, "error.message").String())

	for _, in := range []string{
		`{"id":"resp_1","status":"failed","error":{"code":"c","message":"m"}}`,
		`{"id":"resp_1","status":"completed","output":[{"text":"misalignment"}],"error":{"misalignment":1}}`,
	} {
		require.Equal(t, in, string(stripOpenAISafetyReviewDetailsFromFailedResponseForClient([]byte(in))))
	}
}

// SSE data lines may omit "type"; the event: line names the event and the
// HTTP SSE path passes that resolved type in.
func TestSanitizeOpenAIFailedEventWithoutTypeFieldStripsSafetyReviewDetails(t *testing.T) {
	failed := []byte(`{"response":{"status":"failed","error":{"code":"misalignment_policy_violation","message":"blocked","misalignment":{"detailed_explanation":"another user's private project summary"}}}}`)
	out, changed := sanitizeOpenAIResponseFailedEventForClient(failed, "response.failed", false)
	require.True(t, changed)
	require.False(t, gjson.GetBytes(out, "response.error.misalignment").Exists())
	require.Equal(t, "blocked", gjson.GetBytes(out, "response.error.message").String())

	errEvent := []byte(`{"error":{"code":"misalignment_policy_violation","message":"blocked","misalignment":{"detailed_explanation":"another user's private project summary"}}}`)
	out, changed = sanitizeOpenAIResponseFailedEventForClient(errEvent, "error", false)
	require.True(t, changed)
	require.False(t, gjson.GetBytes(out, "error.misalignment").Exists())
	require.NotContains(t, string(out), "another user's private")
}

func TestSanitizeOpenAIResponseFailedEventRewritesQuotaExhaustedMessage(t *testing.T) {
	failed := []byte(`{"type":"response.failed","response":{"id":"resp_1","status":"failed","error":{"type":"rate_limit_error","code":"insufficient_quota","message":"OpenCode Go: OpenCode Go usage limit reached (5-hour, resets in 4h 18m). https://opencode.ai/console/org_example"}}}`)
	out, changed := sanitizeOpenAIResponseFailedEventForClient(failed, "response.failed", false)
	require.True(t, changed)
	require.Equal(t, "rate_limit_error", gjson.GetBytes(out, "response.error.type").String())
	require.Equal(t, "upstream_rate_limited", gjson.GetBytes(out, "response.error.code").String())
	require.Equal(t, "Upstream rate limit exceeded, please retry later", gjson.GetBytes(out, "response.error.message").String())
	require.NotContains(t, string(out), "OpenCode")
	require.NotContains(t, string(out), "opencode.ai")

	errEvent := []byte(`{"type":"error","error":{"type":"GoUsageLimitError","code":"usage_limit_reached","message":"5-hour usage limit reached. Resets in 4hr 59min."}}`)
	out, changed = sanitizeOpenAIResponseFailedEventForClient(errEvent, "error", false)
	require.True(t, changed)
	require.Equal(t, "upstream_rate_limited", gjson.GetBytes(out, "error.code").String())
	require.Equal(t, "Upstream rate limit exceeded, please retry later", gjson.GetBytes(out, "error.message").String())
	require.NotContains(t, string(out), "Resets in")

	// 普通限流错误保持原样，客户端仍可读取上游给出的重试时间。
	throttle := []byte(`{"type":"error","error":{"type":"rate_limit_error","code":"rate_limit_exceeded","message":"try again in 30s"}}`)
	out, changed = sanitizeOpenAIResponseFailedEventForClient(throttle, "error", false)
	require.False(t, changed)
	require.Equal(t, "try again in 30s", gjson.GetBytes(out, "error.message").String())
}
