package server

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestDeepseekToolsPage(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	registerDeepseekToolsPage(r)

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/deepseek-tools", nil)
	r.ServeHTTP(w, req)

	require.Equal(t, http.StatusOK, w.Code)
	require.Contains(t, w.Header().Get("Content-Type"), "text/html")
	require.Contains(t, w.Body.String(), "DeepSeek 工具全家桶 API")
	require.Equal(t, "DENY", w.Header().Get("X-Frame-Options"))
	require.Contains(t, w.Header().Get("Content-Security-Policy"), "frame-ancestors 'none'")
}
