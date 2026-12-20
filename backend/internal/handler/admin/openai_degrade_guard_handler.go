package admin

import (
	"errors"
	"net/http"

	"github.com/Wei-Shaw/sub2api/internal/pkg/response"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
)

// OpenAIDegradeGuard 是本地 DSH 降智检测任务的内部上报入口。
// 不是面向管理面 UI；路由仅注册在 /api/v1/internal/openai-degrade-guard，
// 请求体必须携带 openai_degrade_guard:config 中的 api_token。
func (h *AccountHandler) OpenAIDegradeGuard(c *gin.Context) {
	if h == nil || h.rateLimitService == nil {
		response.Error(c, http.StatusServiceUnavailable, "degrade guard service unavailable")
		return
	}
	var req service.OpenAIDegradeGuardRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, "invalid request: "+err.Error())
		return
	}
	result, err := h.rateLimitService.HandleOpenAIDegradeGuardRequest(c.Request.Context(), req)
	if err != nil {
		if errors.Is(err, service.ErrOpenAIDegradeGuardUnauthorized) {
			response.Error(c, http.StatusForbidden, "unauthorized")
			return
		}
		response.Error(c, http.StatusBadRequest, err.Error())
		return
	}
	response.Success(c, result)
}
