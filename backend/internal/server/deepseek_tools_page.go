package server

import (
	"net/http"

	"github.com/gin-gonic/gin"
)

const deepseekToolsPageCSP = "default-src 'none'; " +
	"style-src 'unsafe-inline'; " +
	"script-src 'unsafe-inline'; " +
	"img-src data:; " +
	"base-uri 'none'; form-action 'none'; " +
	"frame-ancestors 'none'"

// registerDeepseekToolsPage 注册 DeepSeek 工具 API 使用说明公开页。
// 该页面是独立静态 HTML，不依赖前端构建产物，便于在通知里直接给外部用户打开。
func registerDeepseekToolsPage(r *gin.Engine) {
	if r == nil || len(deepseekToolsPageHTML) == 0 {
		return
	}
	r.GET("/deepseek-tools", func(c *gin.Context) {
		c.Header("X-Frame-Options", "DENY")
		c.Header("Content-Security-Policy", deepseekToolsPageCSP)
		c.Data(http.StatusOK, "text/html; charset=utf-8", deepseekToolsPageHTML)
	})
}
