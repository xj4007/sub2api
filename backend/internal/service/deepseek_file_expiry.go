package service

import (
	"bytes"
	"mime"
	"strconv"
	"strings"
)

// deepseekFileDefaultExpirySeconds 是本站对 /v1/files 上传的默认保留时长：
// 12 小时。客户端显式传入更短的 expires_after 时按其值；传更长或未传时
// 统一压到 12 小时，避免上游账号的 10,000 文件 / 25 GiB 配额被长期占用。
const deepseekFileDefaultExpirySeconds = 12 * 60 * 60

// ensureDeepseekFileExpiry 在 multipart 上传体缺少 expires_after 时补上
// expires_after[anchor]=created_at 与 expires_after[seconds]=12h；如果客户端
// 传了更长有效期，则把 seconds 替换为 12h。返回的 body 保持原 boundary 和
// 文件字节不变，Content-Length 由 http.Request 按新 body 自动计算。
func ensureDeepseekFileExpiry(contentType string, body []byte) []byte {
	mediaType, params, err := mime.ParseMediaType(strings.TrimSpace(contentType))
	if err != nil || !strings.HasPrefix(mediaType, "multipart/") {
		return body
	}
	boundary := strings.TrimSpace(params["boundary"])
	if boundary == "" || len(body) == 0 {
		return body
	}

	secondsMarker := []byte(`name="expires_after[seconds]"`)
	if idx := bytes.Index(body, secondsMarker); idx >= 0 {
		start, end, ok := deepseekMultipartFieldValueRange(body, idx)
		if !ok {
			return body
		}
		seconds, parseErr := strconv.Atoi(strings.TrimSpace(string(body[start:end])))
		if parseErr != nil || seconds <= deepseekFileDefaultExpirySeconds {
			return body
		}
		replacement := strconv.Itoa(deepseekFileDefaultExpirySeconds)
		out := make([]byte, 0, len(body)-(end-start)+len(replacement))
		out = append(out, body[:start]...)
		out = append(out, replacement...)
		out = append(out, body[end:]...)
		return out
	}

	// 只在客户端完全没有传 expires_after 时补默认值；只传了 anchor 或只传了
	// seconds 的非法请求交给上游返回 400，避免这里拼出更难排查的表单。
	if bytes.Contains(body, []byte(`name="expires_after[anchor]"`)) {
		return body
	}
	boundaryToken := []byte("--" + boundary)
	pos := bytes.Index(body, boundaryToken)
	if pos < 0 {
		return body
	}
	prefix := []byte("--" + boundary + "\r\n" +
		"Content-Disposition: form-data; name=\"expires_after[anchor]\"\r\n\r\n" +
		"created_at\r\n" +
		"--" + boundary + "\r\n" +
		"Content-Disposition: form-data; name=\"expires_after[seconds]\"\r\n\r\n" +
		strconv.Itoa(deepseekFileDefaultExpirySeconds) + "\r\n")
	out := make([]byte, 0, len(prefix)+len(body))
	out = append(out, body[:pos]...)
	out = append(out, prefix...)
	out = append(out, body[pos:]...)
	return out
}

// deepseekMultipartFieldValueRange 返回 multipart 字段头的值区间（不含结尾 CRLF）。
func deepseekMultipartFieldValueRange(body []byte, markerIdx int) (int, int, bool) {
	sepRel := bytes.Index(body[markerIdx:], []byte("\r\n\r\n"))
	if sepRel < 0 {
		return 0, 0, false
	}
	start := markerIdx + sepRel + 4
	endRel := bytes.Index(body[start:], []byte("\r\n"))
	if endRel < 0 {
		return 0, 0, false
	}
	return start, start + endRel, true
}
