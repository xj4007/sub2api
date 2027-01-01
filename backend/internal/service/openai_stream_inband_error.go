package service

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// openAIStreamInBandError describes an upstream error delivered inside an HTTP
// 200 SSE stream (for example an OpenAI-compatible gateway answering a
// streaming request with `data: {"error": {...}}` or an `event: error` frame).
//
// UpstreamMessage is kept for ops/logging only. ClientCode and ClientMessage
// are the only fields allowed to reach a downstream client: upstream error
// bodies frequently embed provider account names, internal endpoints, quota
// reset times and console URLs that must not be exposed through the gateway.
type openAIStreamInBandError struct {
	SemanticStatus  int
	UpstreamCode    string
	UpstreamMessage string
	ClientCode      string
	ClientMessage   string
	Payload         []byte
}

// isOpenAISSEErrorEventLine reports whether a trimmed SSE line is an `event:
// error` field. The matching data line is intercepted by
// parseOpenAIStreamInBandError; dropping the event line prevents clients from
// seeing an empty/unsanitized error frame even when the upstream splits the
// event and data into separate lines.
func isOpenAISSEErrorEventLine(line string) bool {
	field, value, ok := strings.Cut(line, ":")
	if !ok || !strings.EqualFold(strings.TrimSpace(field), "event") {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(value), "error")
}

// parseOpenAIStreamInBandError recognizes upstream SSE data payloads that
// carry an error and classifies them into a fixed, client-safe error. It
// supports OpenAI (`{"error":{"message":...}}`), Anthropic-style
// (`{"type":"error","error":{...}}`) and flat `{"error":"..."}` shapes.
func parseOpenAIStreamInBandError(payload []byte) (*openAIStreamInBandError, bool) {
	trimmed := bytes.TrimSpace(payload)
	if len(trimmed) == 0 || !gjson.ValidBytes(trimmed) {
		return nil, false
	}

	errResult := gjson.GetBytes(trimmed, "error")
	errorPath := "error"
	hasError := errResult.Exists() && errResult.Type != gjson.Null
	if !hasError {
		errResult = gjson.GetBytes(trimmed, "response.error")
		if errResult.Exists() && errResult.Type != gjson.Null {
			errorPath = "response.error"
			hasError = true
		}
	}
	errType := strings.ToLower(strings.TrimSpace(gjson.GetBytes(trimmed, "type").String()))
	if !hasError && errType != "error" && errType != "response.failed" {
		return nil, false
	}

	upstreamMessage := strings.TrimSpace(extractOpenAISSEErrorMessage(trimmed))
	if upstreamMessage == "" && errResult.Type == gjson.String {
		upstreamMessage = sanitizeUpstreamErrorMessage(strings.TrimSpace(errResult.Str))
	}
	if upstreamMessage == "" {
		upstreamMessage = "Upstream response error"
	}

	code := strings.TrimSpace(extractUpstreamErrorCode(trimmed))
	if code == "" && hasError {
		code = strings.TrimSpace(gjson.GetBytes(trimmed, errorPath+".code").String())
	}
	providerType := ""
	if hasError {
		providerType = strings.TrimSpace(gjson.GetBytes(trimmed, errorPath+".type").String())
	}
	if providerType == "" {
		providerType = strings.TrimSpace(gjson.GetBytes(trimmed, "type").String())
	}
	if strings.EqualFold(providerType, "error") || strings.EqualFold(providerType, "response.failed") {
		providerType = ""
	}

	status := openAIStreamFailureStatus(trimmed, upstreamMessage)
	if openAIStreamQuotaOrRateLimitError(code, providerType, upstreamMessage) {
		status = http.StatusTooManyRequests
	}
	if status < http.StatusBadRequest {
		status = http.StatusBadGateway
	}
	clientCode, clientMessage := openAIStreamClientErrorForStatus(status)

	return &openAIStreamInBandError{
		SemanticStatus:  status,
		UpstreamCode:    code,
		UpstreamMessage: upstreamMessage,
		ClientCode:      clientCode,
		ClientMessage:   clientMessage,
		Payload:         append([]byte(nil), trimmed...),
	}, true
}

// newOpenAIStreamInBandErrorFromData classifies a data payload that followed
// an `event: error` line. Some providers emit a bare message shape for the
// event and omit the usual `error` object; treating the event as authoritative
// avoids forwarding that payload to the client.
func newOpenAIStreamInBandErrorFromData(payload []byte) *openAIStreamInBandError {
	upstreamMessage := strings.TrimSpace(extractOpenAISSEErrorMessage(payload))
	if upstreamMessage == "" {
		upstreamMessage = "Upstream response error"
	}
	clientCode, clientMessage := openAIStreamClientErrorForStatus(http.StatusBadGateway)
	return &openAIStreamInBandError{
		SemanticStatus:  http.StatusBadGateway,
		UpstreamMessage: upstreamMessage,
		ClientCode:      clientCode,
		ClientMessage:   clientMessage,
		Payload:         append([]byte(nil), bytes.TrimSpace(payload)...),
	}
}

// openAIStreamQuotaOrRateLimitError recognizes terminal quota/usage-limit
// wording regardless of which field carries it. These must map to 429 rather
// than a generic 400/502 so failover and cooldown see the real account state.
func openAIStreamQuotaOrRateLimitError(code, errType, message string) bool {
	for _, value := range []string{code, errType, message} {
		lower := strings.ToLower(strings.TrimSpace(value))
		if lower == "" {
			continue
		}
		for _, needle := range []string{
			"insufficient_quota",
			"insufficient quota",
			"usage_limit",
			"usage limit",
			"quota_exceeded",
			"quota exceeded",
			"quota_exhausted",
			"quota exhausted",
			"rate_limit",
			"rate limit",
			"too many requests",
			"gousagelimiterror",
			"billing",
			"balance",
			"credit",
			"funds",
			"payment",
			"recharge",
			"积分",
			"余额",
			"充值",
			"额度",
			"配额",
			"欠费",
		} {
			if strings.Contains(lower, needle) {
				return true
			}
		}
	}
	return false
}

// openAIStreamQuotaExhaustedError is the stricter quota-only variant used for
// rewriting upstream messages. Generic rate-limit wording is left intact there
// because clients may rely on provider retry hints for ordinary throttling;
// only exhausted quota/usage-limit errors must never expose account details.
func openAIStreamQuotaExhaustedError(code, errType, message string) bool {
	for _, value := range []string{code, errType, message} {
		lower := strings.ToLower(strings.TrimSpace(value))
		if lower == "" {
			continue
		}
		for _, needle := range []string{
			"insufficient_quota",
			"insufficient quota",
			"usage_limit",
			"usage limit",
			"quota_exceeded",
			"quota exceeded",
			"quota_exhausted",
			"quota exhausted",
			"gousagelimiterror",
			"billing",
			"balance",
			"credit",
			"funds",
			"payment",
			"recharge",
			"积分",
			"余额",
			"充值",
			"额度",
			"配额",
			"欠费",
		} {
			if strings.Contains(lower, needle) {
				return true
			}
		}
	}
	return false
}

// openAIStreamQuotaExhaustedPayload reports whether a failed/error event
// payload carries an exhausted-quota error in either OpenAI error path.
func openAIStreamQuotaExhaustedPayload(payload []byte, message string) bool {
	if len(payload) == 0 || !gjson.ValidBytes(payload) {
		return false
	}
	for _, path := range []string{"response.error", "error"} {
		errorObj := gjson.GetBytes(payload, path)
		if !errorObj.IsObject() {
			continue
		}
		errorMessage := errorObj.Get("message").String()
		if strings.TrimSpace(errorMessage) == "" {
			errorMessage = message
		}
		if openAIStreamQuotaExhaustedError(
			errorObj.Get("code").String(),
			errorObj.Get("type").String(),
			errorMessage,
		) {
			return true
		}
	}
	return false
}

// sanitizeOpenAIQuotaFailedEventForClient rewrites an exhausted-quota error
// carried in an `error` or `response.failed` event to the fixed rate-limit
// envelope. The event fields are otherwise kept intact.
func sanitizeOpenAIQuotaFailedEventForClient(payload []byte) ([]byte, bool) {
	if len(payload) == 0 || !gjson.ValidBytes(payload) {
		return payload, false
	}
	for _, path := range []string{"response.error", "error"} {
		errorObj := gjson.GetBytes(payload, path)
		if !errorObj.IsObject() {
			continue
		}
		if !openAIStreamQuotaExhaustedError(
			errorObj.Get("code").String(),
			errorObj.Get("type").String(),
			errorObj.Get("message").String(),
		) {
			continue
		}
		updated := payload
		for key, value := range map[string]string{
			"type":    "rate_limit_error",
			"code":    "upstream_rate_limited",
			"message": "Upstream rate limit exceeded, please retry later",
		} {
			next, err := sjson.SetBytes(updated, path+"."+key, value)
			if err != nil {
				return payload, false
			}
			updated = next
		}
		return updated, !bytes.Equal(updated, payload)
	}
	return payload, false
}

// openAIStreamClientErrorForStatus maps a semantic upstream status to a fixed
// client-safe code/message. Mirrors handler.mapUpstreamError messages so a
// stream error and a non-stream error with the same semantic status present the
// same sanitized text.
func openAIStreamClientErrorForStatus(status int) (code, message string) {
	switch status {
	case http.StatusUnauthorized:
		return "upstream_auth_failed", "Upstream authentication failed, please contact administrator"
	case http.StatusForbidden:
		return "upstream_access_forbidden", "Upstream access forbidden, please contact administrator"
	case http.StatusTooManyRequests:
		return "upstream_rate_limited", "Upstream rate limit exceeded, please retry later"
	case 529:
		return "upstream_overloaded", "Upstream service overloaded, please retry later"
	case http.StatusInternalServerError, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return "upstream_unavailable", "Upstream service temporarily unavailable"
	default:
		return "upstream_stream_error", "Upstream request failed"
	}
}

// openAIStreamClientErrorType maps a semantic upstream status to the standard
// OpenAI error type used in local error envelopes.
func openAIStreamClientErrorType(status int) string {
	switch status {
	case http.StatusUnauthorized:
		return "authentication_error"
	case http.StatusForbidden:
		return "permission_error"
	case http.StatusTooManyRequests:
		return "rate_limit_error"
	case 529:
		return "overloaded_error"
	default:
		return "upstream_error"
	}
}

// openAIStreamClientErrorBody builds a sanitized OpenAI error envelope. It
// never embeds fields from the upstream error payload.
func openAIStreamClientErrorBody(status int, code, message string) []byte {
	body, err := json.Marshal(map[string]any{
		"error": map[string]any{
			"type":    openAIStreamClientErrorType(status),
			"code":    code,
			"message": message,
		},
	})
	if err != nil || len(body) == 0 {
		return []byte(`{"error":{"type":"upstream_error","code":"upstream_stream_error","message":"Upstream request failed"}}`)
	}
	return body
}

// newOpenAIRawStreamInBandFailoverError converts an in-band upstream error
// observed before any client output into a failover error. ResponseBody carries
// only the sanitized client envelope so failover exhaustion and passthrough
// rules cannot re-expose the upstream error text.
func (s *OpenAIGatewayService) newOpenAIRawStreamInBandFailoverError(
	c *gin.Context,
	resp *http.Response,
	account *Account,
	upstreamModel string,
	inBand *openAIStreamInBandError,
) *UpstreamFailoverError {
	var headers http.Header
	upstreamRequestID := ""
	if resp != nil {
		headers = resp.Header
		upstreamRequestID = strings.TrimSpace(resp.Header.Get("x-request-id"))
	}
	statusCode, shouldDisable := s.handleOpenAIStreamTerminalAccountSideEffects(
		c, account, inBand.Payload, inBand.UpstreamMessage, headers, upstreamModel,
	)
	if statusCode < http.StatusBadRequest {
		statusCode = inBand.SemanticStatus
	}
	s.recordOpenAIStreamUpstreamError(c, account, false, upstreamRequestID, "failover", inBand.Payload, inBand.UpstreamMessage)

	failoverErr := s.newOpenAIAccountFailoverError(
		account, statusCode, headers, inBand.Payload, inBand.UpstreamMessage, shouldDisable, false,
	)
	clientCode, clientMessage := openAIStreamClientErrorForStatus(statusCode)
	failoverErr.ResponseBody = openAIStreamClientErrorBody(statusCode, clientCode, clientMessage)
	return failoverErr
}

// newOpenAIRawStreamInBandOutputError records an in-band upstream error that
// arrived after client-visible output started, and returns the typed error the
// handler turns into a sanitized SSE error event.
func (s *OpenAIGatewayService) newOpenAIRawStreamInBandOutputError(
	c *gin.Context,
	resp *http.Response,
	account *Account,
	upstreamModel string,
	inBand *openAIStreamInBandError,
) error {
	var headers http.Header
	upstreamRequestID := ""
	if resp != nil {
		headers = resp.Header
		upstreamRequestID = strings.TrimSpace(resp.Header.Get("x-request-id"))
	}
	s.handleOpenAIStreamTerminalAccountSideEffects(
		c, account, inBand.Payload, inBand.UpstreamMessage, headers, upstreamModel,
	)
	s.recordOpenAIStreamUpstreamError(c, account, false, upstreamRequestID, openAIStreamFailedAfterOutputKind, inBand.Payload, inBand.UpstreamMessage)
	return newOpenAIUpstreamInBandStreamError(
		fmt.Errorf("upstream in-band error: %s", inBand.UpstreamMessage),
		inBand.ClientCode, inBand.ClientMessage,
	)
}
