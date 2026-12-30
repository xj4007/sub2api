package service

import (
	"net/http"
	"strings"
)

// OpenAI 客户端错误策略：
//
// 1. 400/404/422 属于调用方请求本身的问题。它们的状态码和（已脱敏的）
//    请求级诊断会保留，客户端需要据此修正参数、定位字段或触发上下文压缩。
// 2. 413 属于请求体限制，可能是某个上游账号/proxy 的限制，因此保留 413
//    并先允许换号；换号耗尽后使用固定文案，不能折叠成通用 5xx。
// 3. 401/402/403/429/5xx 等运营类上游错误统一映射为网关固定状态码和文案，
//    上游账号、计费、迁移地址或原始错误文本只进入 Ops/服务日志。
// 4. response.incomplete（例如 reason=max_output_tokens）不是错误，由流式
//    终止事件原样透传，不进入这里的错误映射。
//
// 本文件只定义策略；调用方必须在写客户端响应前完成 Ops 记录，保留上游
// 详情供内部排查。

func isOpenAIRequestScopedClientStatus(statusCode int) bool {
	switch statusCode {
	case http.StatusBadRequest,
		http.StatusNotFound,
		http.StatusRequestEntityTooLarge,
		http.StatusUnprocessableEntity:
		return true
	default:
		return false
	}
}

// OpenAIStandardUpstreamClientError 返回运营类上游错误的标准客户端状态码、
// 错误类型和固定文案。它不读取上游响应体，调用方仍应保留原始详情到日志。
func OpenAIStandardUpstreamClientError(statusCode int) (int, string, string) {
	switch statusCode {
	case http.StatusUnauthorized:
		return http.StatusBadGateway, "upstream_error", "Upstream authentication failed, please contact administrator"
	case http.StatusForbidden:
		return http.StatusBadGateway, "upstream_error", "Upstream access forbidden, please contact administrator"
	case http.StatusRequestEntityTooLarge:
		return http.StatusRequestEntityTooLarge, "invalid_request_error", OpenAIRequestBodyTooLargeClientMessage
	case http.StatusTooManyRequests:
		return http.StatusTooManyRequests, "rate_limit_error", "Upstream rate limit exceeded, please retry later"
	case 529:
		return http.StatusServiceUnavailable, "upstream_error", "Upstream service overloaded, please retry later"
	case http.StatusInternalServerError,
		http.StatusBadGateway,
		http.StatusServiceUnavailable,
		http.StatusGatewayTimeout:
		return http.StatusBadGateway, "upstream_error", "Upstream service temporarily unavailable"
	default:
		return http.StatusBadGateway, "upstream_error", "Upstream request failed"
	}
}

// OpenAIClientErrorForUpstream 统一非结构性 HTTP 上游错误的客户端状态码/文案。
// 400/404/422 保留调用方请求诊断，413 固定文案，其余走运营类错误表。
func OpenAIClientErrorForUpstream(statusCode int, upstreamMsg string) (int, string, string) {
	if statusCode == http.StatusRequestEntityTooLarge {
		return http.StatusRequestEntityTooLarge, "invalid_request_error", OpenAIRequestBodyTooLargeClientMessage
	}
	if !isOpenAIRequestScopedClientStatus(statusCode) {
		return OpenAIStandardUpstreamClientError(statusCode)
	}

	message := strings.TrimSpace(upstreamMsg)
	if message == "" {
		message = openAIUpstreamClientErrorFallbackMessage
	}
	errType := "api_error"
	switch statusCode {
	case http.StatusBadRequest, http.StatusUnprocessableEntity:
		errType = "invalid_request_error"
	case http.StatusNotFound:
		errType = "not_found_error"
	}
	return statusCode, errType, message
}

// OpenAICompatClientErrorType 返回兼容入口的标准错误类型。
func OpenAICompatClientErrorType(statusCode int) string {
	switch statusCode {
	case http.StatusBadRequest, http.StatusRequestEntityTooLarge, http.StatusUnprocessableEntity:
		return "invalid_request_error"
	case http.StatusNotFound:
		return "not_found_error"
	case http.StatusTooManyRequests:
		return "rate_limit_error"
	case http.StatusUnauthorized, http.StatusForbidden:
		return "upstream_error"
	default:
		if statusCode >= 500 {
			return "upstream_error"
		}
		return "api_error"
	}
}

// OpenAICompatClientError 是兼容入口（Chat Completions / Responses）共用的
// 最终客户端错误映射。保留 400/404/422 的诊断，413 使用固定文案并保持状态，
// 其他状态统一为运营类固定错误，避免暴露上游地址、账号或迁移提示。
func OpenAICompatClientError(statusCode int, upstreamMessage string) (int, string) {
	status, _, message := OpenAIClientErrorForUpstream(statusCode, upstreamMessage)
	return status, message
}
