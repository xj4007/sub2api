package service

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Wei-Shaw/sub2api/internal/pkg/openai_compat"
	"github.com/Wei-Shaw/sub2api/internal/util/urlvalidator"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
	"golang.org/x/net/idna"
)

// smartTTFTBaseURL 只判断守卫范围，不代表允许发探测。protocol 是实际出站协议。
// API Key 不猜测默认目的地；OAuth 的实际目的地固定，只可参与被动统计。
func smartTTFTBaseURL(account *Account, protocol string) (string, bool) {
	if account == nil || account.IsShadow() || !isNativeUpstreamProtocol(protocol) {
		return "", false
	}
	base := account.GetCredential("base_url")
	switch account.Platform {
	case PlatformOpenAI:
		if protocol == APIProtocolAnthropic {
			return "", false
		}
		if account.IsOpenAIOAuth() {
			return strings.TrimSuffix(chatgptCodexURL, "/responses"), true
		}
		if !account.IsOpenAIApiKey() {
			return "", false
		}
	case PlatformDeepseek:
		if account.Type != AccountTypeAPIKey {
			return "", false
		}
		if account.IsAdaptiveAPIProtocol() {
			// 与转发一致：仅 Chat 可回退显式 base_url；其他分地址缺失时
			// getter 返回官方默认值，不能借用 Chat 地址作为第三方证明。
			base = account.GetCNProtocolBaseURL(protocol)
		} else if account.GetAPIProtocol() != protocol {
			return "", false
		}
	default:
		return "", false
	}

	base, err := urlvalidator.ValidateURLFormat(base, true)
	if err != nil || strings.ContainsAny(base, "?#") {
		return "", false
	}
	u, err := url.Parse(base)
	if err != nil || u.User != nil || strings.HasSuffix(u.Host, ":") {
		return "", false
	}
	host := u.Hostname()
	if net.ParseIP(host) == nil {
		// HTTP 客户端会先把国际化域名转为 ASCII。去掉 DNS 根点再精确比较，
		// 不对账号名、路径或包含 deepseek 的第三方主机做子串匹配。
		host, err = idna.Lookup.ToASCII(host)
		if err != nil {
			return "", false
		}
		host = strings.TrimRight(host, ".")
		if host == "" || strings.EqualFold(host, "api.deepseek.com") {
			return "", false
		}
	}
	return base, true
}

// executeSmartTTFTProbe 只发一次无用户上下文的极小请求。不要调用 Forward、
// sendCCUpstreamRequest 或其错误处置链：探测不写用量、不触发限流或其他守卫。
func (s *OpenAIGatewayService) executeSmartTTFTProbe(ctx context.Context, account *Account, model, protocol string) (int, error) {
	if s == nil || s.httpUpstream == nil || ctx == nil || account == nil || account.Type != AccountTypeAPIKey {
		return 0, errors.New("probe_unavailable")
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	base, ok := smartTTFTBaseURL(account, protocol)
	if !ok || (protocol != APIProtocolChatCompletions && !(protocol == APIProtocolResponses && account.IsOpenAI() && openai_compat.ShouldUseResponsesAPI(account.Extra))) {
		return 0, errors.New("probe_unsupported_target")
	}
	base, err := s.validateUpstreamBaseURL(base)
	if err != nil {
		return 0, errors.New("probe_invalid_base_url")
	}
	key := strings.TrimSpace(account.GetOpenAIProtocolAPIKey())
	if key == "" {
		return 0, errors.New("probe_missing_api_key")
	}
	model = strings.TrimSpace(model)
	upstreamModel := normalizeOpenAIModelForUpstream(account, resolveOpenAIForwardModel(account, model, ""))
	if model == "" || upstreamModel == "" {
		return 0, errors.New("probe_missing_model")
	}

	var target string
	var body []byte
	if protocol == APIProtocolResponses {
		target = buildOpenAIResponsesURLForPlatform(account.Platform, base)
		// 沿用优先级探测的 Responses 结构、限制和身份头，但不要发送长 Codex 指令。
		body, err = sjson.SetBytes(openAIPriorityProbePayload(upstreamModel), "instructions", "Be brief.")
	} else {
		target = buildOpenAIChatCompletionsURL(base)
		// 两种协议都不注册 tools/functions，默认禁用工具。
		payload := map[string]any{
			"model": upstreamModel, "stream": true,
			"messages": []map[string]string{{"role": "user", "content": "Reply with OK."}},
		}
		if account.IsOpenAI() {
			payload["max_completion_tokens"] = openAIPriorityProbeMaxOutputTokens
		} else {
			payload["max_tokens"] = openAIPriorityProbeMaxOutputTokens
		}
		body, err = json.Marshal(payload)
	}
	if err != nil {
		return 0, errors.New("probe_invalid_payload")
	}
	ctx = WithHTTPUpstreamRedirectsDisabled(withoutHeaderOverrideRequestScope(ctx))
	ctx = WithHTTPUpstreamProfile(ctx, HTTPUpstreamProfileOpenAI)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		return 0, errors.New("probe_build_request")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Authorization", "Bearer "+key)
	if protocol == APIProtocolResponses {
		applyOpenAICodexProbeHeaders(req.Header)
	} else {
		if ua := account.GetOpenAIUserAgent(); ua != "" {
			req.Header.Set("User-Agent", ua)
		}
		applyOpenCodeUpstreamUserAgent(account, target, req.Header)
	}
	account.ApplyHeaderOverrides(ctx, req.Header)
	if protocol == APIProtocolChatCompletions {
		applyOpenCodeSessionHeader(nil, account, target, req.Header, body)
	}
	proxyURL := ""
	if account.ProxyID != nil {
		if account.Proxy == nil {
			return 0, errors.New("probe_proxy_unavailable")
		}
		proxyURL = account.Proxy.URL()
	}
	start := time.Now()
	resp, err := s.httpUpstream.Do(req, proxyURL, account.ID, account.Concurrency)
	if resp != nil && resp.Body != nil {
		defer resp.Body.Close()
	}
	if err != nil || resp == nil || resp.Body == nil {
		return 0, errors.New("probe_request_failed")
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return 0, fmt.Errorf("probe_http_status:%d", resp.StatusCode)
	}
	if contentType, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type")); err != nil || contentType != "text/event-stream" {
		return 0, errors.New("probe_not_sse")
	}
	return readSmartTTFTProbe(ctx, resp.Body, protocol, start)
}

var errSmartTTFTProbeFrame = errors.New("probe_invalid_or_failed_frame")

// 旧优先级探测接受非流式 JSON 和语义元事件；复测更严格，只认实际增量。
func readSmartTTFTProbe(ctx context.Context, body io.Reader, protocol string, start time.Time) (int, error) {
	reader := &io.LimitedReader{R: body, N: openAIPriorityProbeMaxBodyBytes + 1}
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 4096), openAIPriorityProbeMaxBodyBytes)
	var parser openAICompatSSEFrameParser
	for {
		var frame openAICompatSSEFrame
		var ok bool
		if scanner.Scan() {
			line := scanner.Text()
			if event, isEvent := extractOpenAISSEEventLine(line); isEvent && (event == "error" || event == "response.failed" || event == "response.incomplete") {
				return 0, errSmartTTFTProbeFrame
			}
			frame, ok = parser.AddLine(line)
		} else {
			if scanner.Err() != nil || reader.N == 0 {
				return 0, errors.New("probe_stream_read_failed")
			}
			if frame, ok = parser.Finish(); !ok {
				return 0, errors.New("probe_no_output")
			}
		}
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		if !ok {
			continue
		}
		output, err := smartTTFTProbeOutput(frame, protocol)
		if err != nil {
			return 0, err
		}
		if output {
			return max(1, int(time.Since(start).Milliseconds())), nil
		}
	}
}

func smartTTFTProbeOutput(frame openAICompatSSEFrame, protocol string) (bool, error) {
	data := strings.TrimSpace(frame.Data)
	if data == "ping" || data == "[PING]" {
		return false, nil
	}
	if !utf8.ValidString(data) || !gjson.Valid(data) {
		return false, errSmartTTFTProbeFrame
	}
	root := gjson.Parse(data)
	if !root.IsObject() || root.Get("error").Type != gjson.Null || root.Get("response.error").Type != gjson.Null ||
		root.Get("status").String() == "failed" || root.Get("response.status").String() == "failed" {
		return false, errSmartTTFTProbeFrame
	}
	typ := root.Get("type").String()
	if typ == "" {
		typ = frame.EventType
	}
	switch typ {
	case "error", "response.failed", "response.incomplete", "response.completed", "response.done":
		return false, errSmartTTFTProbeFrame
	case "ping", "keepalive", "usage":
		return false, nil
	}
	if protocol == APIProtocolResponses {
		switch typ {
		case "response.output_text.delta", "response.reasoning_text.delta", "response.reasoning_summary_text.delta",
			"response.function_call_arguments.delta", "response.custom_tool_call_input.delta":
			delta := root.Get("delta")
			if delta.Type != gjson.String {
				return false, errSmartTTFTProbeFrame
			}
			return strings.TrimSpace(delta.Str) != "", nil
		default:
			if strings.HasPrefix(typ, "response.") || root.Get("usage").IsObject() {
				return false, nil
			}
			return false, errSmartTTFTProbeFrame
		}
	}

	choices := root.Get("choices")
	if !choices.IsArray() || len(choices.Array()) == 0 {
		if root.Get("usage").IsObject() {
			return false, nil
		}
		return false, errSmartTTFTProbeFrame
	}
	for _, choice := range choices.Array() {
		delta := choice.Get("delta")
		if !delta.IsObject() || choice.Get("error").Type != gjson.Null || delta.Get("error").Type != gjson.Null || choice.Get("finish_reason").String() == "error" {
			return false, errSmartTTFTProbeFrame
		}
		for _, field := range []string{"content", "reasoning_content", "reasoning", "thinking", "function_call.name", "function_call.arguments"} {
			v := delta.Get(field)
			if v.Type != gjson.Null && v.Type != gjson.String {
				return false, errSmartTTFTProbeFrame
			}
			if strings.TrimSpace(v.Str) != "" {
				return true, nil
			}
		}
		for _, call := range delta.Get("tool_calls").Array() {
			for _, field := range []string{"function.name", "function.arguments", "custom.input"} {
				if v := call.Get(field); v.Type == gjson.String && strings.TrimSpace(v.Str) != "" {
					return true, nil
				}
			}
		}
	}
	return false, nil
}
