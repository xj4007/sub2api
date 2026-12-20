package routes

import (
	"github.com/Wei-Shaw/sub2api/internal/handler"
	"github.com/gin-gonic/gin"
)

// RegisterOpenAIDegradeGuardRoutes 注册本地 DSH 降智检测任务的内部回调。
// 该接口不在管理面，凭 openai_degrade_guard:config.api_token 校验请求。
func RegisterOpenAIDegradeGuardRoutes(v1 *gin.RouterGroup, h *handler.Handlers) {
	v1.POST("/internal/openai-degrade-guard", h.Admin.Account.OpenAIDegradeGuard)
}
