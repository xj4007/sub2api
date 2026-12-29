package service

import (
	"bytes"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

const expiryTestContentType = "multipart/form-data; boundary=b"

func expiryTestBody(fields ...string) []byte {
	var b strings.Builder
	for _, f := range fields {
		b.WriteString("--b\r\nContent-Disposition: form-data; name=\"")
		b.WriteString(f)
		b.WriteString("\"\r\n\r\n")
		b.WriteString("value-" + f)
		b.WriteString("\r\n")
	}
	b.WriteString("--b\r\nContent-Disposition: form-data; name=\"file\"; filename=\"a.png\"\r\nContent-Type: image/png\r\n\r\n")
	b.WriteString("PNGDATA")
	b.WriteString("\r\n--b--\r\n")
	return []byte(b.String())
}

func TestEnsureDeepseekFileExpiry_Default(t *testing.T) {
	body := expiryTestBody("purpose")
	out := ensureDeepseekFileExpiry(expiryTestContentType, body)

	require.Contains(t, string(out), `name="expires_after[anchor]"`)
	require.Contains(t, string(out), "created_at")
	require.Contains(t, string(out), `name="expires_after[seconds]"`)
	require.Contains(t, string(out), "43200")
	require.Contains(t, string(out), "PNGDATA", "file bytes must be preserved")
	require.Contains(t, string(out), "name=\"file\"; filename=\"a.png\"")
	// 注入后仍是完整 multipart：第一段之前是 boundary，结尾 boundary 仍在。
	require.True(t, strings.HasPrefix(string(out), "--b\r\n"))
	require.True(t, strings.HasSuffix(string(out), "--b--\r\n"))
}

func TestEnsureDeepseekFileExpiry_KeepsShorterClientValue(t *testing.T) {
	body := expiryTestBody("purpose", "expires_after[anchor]", "expires_after[seconds]")
	body = bytes.Replace(body, []byte("value-expires_after[seconds]"), []byte("3600"), 1)
	out := ensureDeepseekFileExpiry(expiryTestContentType, body)
	require.Equal(t, body, out, "shorter explicit expiry must be kept")
}

func TestEnsureDeepseekFileExpiry_ClampsLongerClientValue(t *testing.T) {
	body := expiryTestBody("purpose", "expires_after[anchor]", "expires_after[seconds]")
	body = bytes.Replace(body, []byte("value-expires_after[seconds]"), []byte("2592000"), 1)
	out := ensureDeepseekFileExpiry(expiryTestContentType, body)
	require.Contains(t, string(out), "\r\n43200\r\n")
	require.NotContains(t, string(out), "2592000")
	require.Contains(t, string(out), "PNGDATA")
}

func TestEnsureDeepseekFileExpiry_IgnoresNonMultipart(t *testing.T) {
	body := []byte(`{"text":"hello"}`)
	require.Equal(t, body, ensureDeepseekFileExpiry("application/json", body))
}
