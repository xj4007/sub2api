package routes

import (
	"github.com/Wei-Shaw/sub2api/internal/handler"
	"github.com/gin-gonic/gin"
)

// RegisterModelIntegrityRoutes 注册模型指纹智商检测公开页与内部上报接口。
//
// 公开接口（无需登录）：
//   - GET /api/v1/public/model-integrity                公开 JSON 快照
//   - GET /api/v1/public/model-integrity/pelican/:id    鹈鹕图 SVG（按需加载）
//   - GET /model-integrity                              公开 HTML 页面（在 engine 层注册，不在 v1 组）
//
// 内部接口（token 校验，复用 degrade guard 配置）：
//   - POST /api/v1/internal/model-integrity  上报公开快照（可附带本轮新增的鹈鹕图）
func RegisterModelIntegrityRoutes(r *gin.Engine, v1 *gin.RouterGroup, h *handler.Handlers) {
	if h == nil || h.ModelIntegrity == nil {
		return
	}
	// 公开 JSON
	v1.GET("/public/model-integrity", h.ModelIntegrity.GetPublicSnapshot)
	// 公开鹈鹕图（快照里的 svg_url 指向这里）
	v1.GET("/public/model-integrity/pelican/:id", h.ModelIntegrity.GetPublicPelicanSVG)
	// 内部上报
	v1.POST("/internal/model-integrity", h.ModelIntegrity.ReportSnapshot)
	// 公开 HTML 页面（engine 层，不走 /api/v1 前缀）
	r.GET("/model-integrity", h.ModelIntegrity.ServePage)
}
