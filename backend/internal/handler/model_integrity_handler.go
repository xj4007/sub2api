package handler

import (
	"errors"
	"net/http"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/pkg/response"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
)

// 内部上报请求体上限：快照 + 本轮新增的鹈鹕图（单张 ≤512 KiB）。
const modelIntegrityReportMaxBodyBytes = 16 << 20

// 鹈鹕图响应头：作为 <img> 加载时不执行脚本；即使有人直接打开图片地址，
// CSP sandbox 也会把它放进独立来源，脚本同样无法执行。
const modelIntegritySVGContentSecurityPolicy = "default-src 'none'; style-src 'unsafe-inline'; img-src data:; font-src data:; sandbox"

// ModelIntegrityHandler 提供模型指纹智商检测的公开页与内部上报入口。
//
// 路由：
//   - GET  /model-integrity                公开 HTML 页面（同源，供自定义菜单 iframe 嵌入）
//   - GET  /api/v1/public/model-integrity  公开 JSON 快照（无需登录）
//   - POST /api/v1/internal/model-integrity 内部上报（凭 openai_degrade_guard:config.api_token）
type ModelIntegrityHandler struct {
	svc         *service.ModelIntegrityService
	tokenGetter func(c *gin.Context) string
	pageHTML    []byte
}

// NewModelIntegrityHandler 创建 handler。
// tokenGetter 返回当前生效的内部 api_token（复用 degrade guard 配置）。
// pageHTML 是公开页面的 HTML 内容（编译期嵌入）。
func NewModelIntegrityHandler(svc *service.ModelIntegrityService, tokenGetter func(c *gin.Context) string, pageHTML []byte) *ModelIntegrityHandler {
	return &ModelIntegrityHandler{svc: svc, tokenGetter: tokenGetter, pageHTML: pageHTML}
}

// SetTokenGetter 注入 token getter（在 router 层调用）。
func (h *ModelIntegrityHandler) SetTokenGetter(fn func(c *gin.Context) string) {
	h.tokenGetter = fn
}

// SetPageHTML 注入公开页面 HTML（在 router 层调用）。
func (h *ModelIntegrityHandler) SetPageHTML(html []byte) {
	h.pageHTML = html
}

// ServePage 返回公开 HTML 页面。
// 该路径必须在 security headers 中间件中豁免 X-Frame-Options: DENY，
// 并允许被自身 origin 嵌入（frame-ancestors 'self'）。
func (h *ModelIntegrityHandler) ServePage(c *gin.Context) {
	if len(h.pageHTML) == 0 {
		c.String(http.StatusNotFound, "model integrity page not available")
		return
	}
	// 覆盖安全头：允许同源 iframe 嵌入。
	c.Header("X-Frame-Options", "SAMEORIGIN")
	c.Header("Content-Security-Policy",
		"default-src 'none'; "+
			"script-src 'self' 'unsafe-inline'; "+
			"style-src 'self' 'unsafe-inline'; "+
			"img-src 'self' data:; "+
			"font-src 'self' data:; "+
			"connect-src 'self'; "+
			"base-uri 'none'; form-action 'none'; "+
			"frame-ancestors 'self'")
	c.Data(http.StatusOK, "text/html; charset=utf-8", h.pageHTML)
}

// GetPublicSnapshot 返回公开 JSON 快照（无需登录）。
func (h *ModelIntegrityHandler) GetPublicSnapshot(c *gin.Context) {
	if h.svc == nil {
		response.Error(c, http.StatusServiceUnavailable, "model integrity service unavailable")
		return
	}
	snap, err := h.svc.GetPublicSnapshot(c.Request.Context())
	if err != nil {
		response.Error(c, http.StatusInternalServerError, "failed to load snapshot")
		return
	}
	if snap == nil {
		response.Success(c, gin.H{
			"schema":    service.ModelIntegritySnapshotSchema,
			"available": false,
			"message":   "暂无检测数据，检测任务尚未上报",
		})
		return
	}
	response.Success(c, snap)
}

// GetPublicPelicanSVG 返回一张鹈鹕图 SVG（无需登录）。
// 地址形如 /api/v1/public/model-integrity/pelican/<id>.svg，由快照里的 svg_url 引用。
func (h *ModelIntegrityHandler) GetPublicPelicanSVG(c *gin.Context) {
	if h.svc == nil {
		c.String(http.StatusServiceUnavailable, "model integrity service unavailable")
		return
	}
	id := strings.TrimSuffix(strings.TrimSpace(c.Param("id")), ".svg")
	svg, err := h.svc.GetPublicArtifact(c.Request.Context(), id)
	if err != nil {
		if errors.Is(err, service.ErrModelIntegrityArtifactNotFound) {
			c.String(http.StatusNotFound, "not found")
			return
		}
		c.String(http.StatusInternalServerError, "failed to load image")
		return
	}
	c.Header("Content-Security-Policy", modelIntegritySVGContentSecurityPolicy)
	c.Header("Cache-Control", "public, max-age=3600")
	c.Header("Content-Disposition", `inline; filename="pelican-`+id+`.svg"`)
	c.Data(http.StatusOK, "image/svg+xml; charset=utf-8", []byte(svg))
}

// ReportSnapshot 是内部上报入口（token 校验）。
func (h *ModelIntegrityHandler) ReportSnapshot(c *gin.Context) {
	if h.svc == nil || h.tokenGetter == nil {
		response.Error(c, http.StatusServiceUnavailable, "model integrity service unavailable")
		return
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, modelIntegrityReportMaxBodyBytes)
	var req service.ModelIntegrityReportRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, "invalid request: "+err.Error())
		return
	}
	expectedToken := h.tokenGetter(c)
	if err := h.svc.ReportSnapshot(c.Request.Context(), req, expectedToken); err != nil {
		if errors.Is(err, service.ErrModelIntegrityUnauthorized) {
			response.Error(c, http.StatusForbidden, "unauthorized")
			return
		}
		response.Error(c, http.StatusBadRequest, err.Error())
		return
	}
	response.Success(c, gin.H{"ok": true})
}
